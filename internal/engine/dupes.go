package engine

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// DupesCriteria lists the fields duplicates can be grouped by.
var DupesCriteria = []string{"hash", "size", "name", "ext", "modified"}

// dupesKey maps a criterion to its partition columns.
var dupesKey = map[string][]string{
	"hash":     {"c.hash_algo", "c.hash"},
	"size":     {"c.size"},
	"name":     {"c.name"},
	"ext":      {"iw_ext(c.name)"},
	"modified": {"c.mtime_ns"},
}

// dupes finds groups of entries sharing the criteria. Groups are formed
// after permission filtering: a group is reported only if at least two of
// its members are visible (and, when hashes are involved, readable) to the
// caller. Groups are ordered by size (largest visible member) descending;
// Limit counts groups.
func (r *run) dupes() (Summary, error) {
	by := r.req.DupesBy
	if len(by) == 0 {
		by = []string{"hash", "size"}
	}
	var crit []string
	for _, b := range by {
		b = strings.ToLower(strings.TrimSpace(b))
		if b == "" || slices.Contains(crit, b) {
			continue
		}
		if !slices.Contains(DupesCriteria, b) {
			return Summary{}, usagef("invalid duplicate criterion %q (allowed: %s)", b, strings.Join(DupesCriteria, ", "))
		}
		crit = append(crit, b)
	}
	if len(crit) == 0 {
		return Summary{}, usagef("no duplicate criteria given")
	}
	if slices.Contains(crit, "hash") {
		// Grouping by hash reveals content: only readable files take part.
		r.needContent, r.anyContent = true, true
	}
	p, err := r.requestPath(false)
	if err != nil {
		return Summary{}, err
	}

	a := arm{from: "current c"}
	r.deletedCond(&a)
	refs := r.exprRefs
	if !slices.Contains(refs, "kind") && !slices.Contains(refs, "type") {
		a.and("c.kind = 'file'")
	}
	if !slices.Contains(refs, "size") {
		a.and("c.size >= 1")
	}
	if slices.Contains(crit, "hash") {
		a.and("c.hash <> ''")
	}
	if p != "" {
		cond, args := subtree("c.path", p)
		a.and(cond, args...)
	}

	var keyCols []string
	for _, c := range crit {
		keyCols = append(keyCols, dupesKey[c]...)
	}
	partition := strings.Join(keyCols, ", ")
	extra := make([]string, 0, len(keyCols)+3)
	for i, k := range keyCols {
		extra = append(extra, fmt.Sprintf("%s AS _k%d", k, i))
	}
	extra = append(extra,
		"COUNT(*) OVER (PARTITION BY "+partition+") AS _n",
		"MAX(c.size) OVER (PARTITION BY "+partition+") AS _gmax",
		"c.size AS _sz")
	inner, args := r.buildSQL(versionRows, []arm{a}, extra, "")

	// Root sees every member, so groups can be streamed in their final
	// order (largest member first). For other callers the SQL window
	// covers members they may not see: groups are collected in key order
	// and ordered by their visible members only, so that neither their
	// membership nor their order depends on hidden files.
	var order []string
	if r.k == nil {
		order = append(order, "_gmax DESC")
	}
	for i := range keyCols {
		order = append(order, fmt.Sprintf("_k%d", i))
	}
	for i, s := range r.sorts {
		if s.desc {
			order = append(order, fmt.Sprintf("_s%d DESC", i))
		} else {
			order = append(order, fmt.Sprintf("_s%d", i))
		}
	}
	order = append(order, "_p", "_v")
	q := "SELECT * FROM (" + inner + ") WHERE _n >= 2 ORDER BY " + strings.Join(order, ", ")

	rows, err := r.tx.QueryContext(r.ctx, q, args...)
	if err != nil {
		return Summary{}, fmt.Errorf("dupes query: %w", err)
	}
	defer rows.Close()

	groups := 0
	emitGroup := func(members []Row) error {
		groups++
		for _, m := range members {
			if _, ok := m["group"]; ok {
				m["group"] = int64(groups)
			}
			if err := r.emitRow(m); err != nil {
				return err
			}
		}
		return nil
	}
	groupLimit := func() bool { return r.req.Limit > 0 && groups >= r.req.Limit }

	// Visible members of the current group, and (non-root) the complete
	// groups waiting to be ordered.
	var (
		curKey  string
		members []Row
		maxSize int64
		pending []dupGroup
	)
	flush := func() error {
		defer func() { members, maxSize = nil, 0 }()
		if len(members) < 2 {
			return nil
		}
		if r.k != nil {
			pending = append(pending, dupGroup{rows: members, max: maxSize})
			return nil
		}
		return emitGroup(members)
	}

	var kb strings.Builder
	for (r.k != nil || !groupLimit()) && rows.Next() {
		d, err := r.scan(rows, versionRows, len(extra))
		if err != nil {
			return Summary{}, err
		}
		kb.Reset()
		for _, v := range d.extra[:len(keyCols)] {
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			fmt.Fprintf(&kb, "%T:%v\x00", v, v)
		}
		if key := kb.String(); key != curKey {
			if err := flush(); err != nil {
				return Summary{}, err
			}
			curKey = key
		}
		row := r.buildRow(d)
		keep, err := r.filter(versionRows, d, row)
		if err != nil {
			return Summary{}, err
		}
		if !keep {
			continue
		}
		members = append(members, row)
		if sz, ok := d.extra[len(extra)-1].(int64); ok && sz > maxSize {
			maxSize = sz
		}
	}
	if err := rows.Err(); err != nil {
		return Summary{}, fmt.Errorf("dupes query: %w", err)
	}
	if r.k != nil || !groupLimit() {
		if err := flush(); err != nil {
			return Summary{}, err
		}
	}
	// Stable: groups of equal size stay in key order, as for root.
	slices.SortStableFunc(pending, func(a, b dupGroup) int { return cmp.Compare(b.max, a.max) })
	for _, g := range pending {
		if groupLimit() {
			break
		}
		if err := emitGroup(g.rows); err != nil {
			return Summary{}, err
		}
	}
	return Summary{Count: r.count, Groups: groups}, nil
}

// dupGroup is a complete duplicate group of visible members.
type dupGroup struct {
	rows []Row
	max  int64 // largest visible member
}
