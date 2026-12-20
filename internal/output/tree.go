package output

import (
	"bufio"
	"io"
	"strings"

	"github.com/daropotter/index-watcher/internal/engine"
)

// treeWriter groups rows into a directory tree by their path field and
// renders it with box-drawing characters after all rows arrived. Rows are
// shown under the name of their last path element followed by the other
// fields; directories that only lead to rows are shown without fields, and
// chains of such directories are joined ("a/b/c"). Siblings keep the order
// of the rows. Paths that do not share a common directory become separate
// roots, labelled with their full path. Rows without a path (a null path:
// an entry moved out of the observed trees, or a path hidden from the
// caller) cannot be placed in the tree; they are listed last under the
// label noPathLabel instead of failing the whole output.
type treeWriter struct {
	w    io.Writer
	f    *formatter
	rows []engine.Row
}

type treeNode struct {
	name     string
	rows     []engine.Row
	children []*treeNode
	index    map[string]*treeNode
}

func (n *treeNode) child(name string) *treeNode {
	if c, ok := n.index[name]; ok {
		return c
	}
	c := &treeNode{name: name, index: map[string]*treeNode{}}
	n.index[name] = c
	n.children = append(n.children, c)
	return c
}

// noPathLabel labels rows that carry no path. Real paths are absolute, so
// the label cannot be mistaken for one.
const noPathLabel = "(no path)"

func (t *treeWriter) Write(r engine.Row) error {
	t.rows = append(t.rows, cloneRow(r))
	return nil
}

func (t *treeWriter) Close(engine.Summary) error {
	root := &treeNode{name: "/", index: map[string]*treeNode{}}
	var cols []string
	for _, c := range t.f.columnsFor(t.rows) {
		if c != "path" {
			cols = append(cols, c)
		}
	}
	noPath := &treeNode{name: noPathLabel}
	for _, r := range t.rows {
		p, _ := r["path"].(string)
		if p == "" {
			noPath.rows = append(noPath.rows, r)
			continue
		}
		n := root
		for _, seg := range strings.Split(p, "/") {
			if seg != "" {
				n = n.child(seg)
			}
		}
		n.rows = append(n.rows, r)
	}

	bw := bufio.NewWriter(t.w)
	for _, top := range treeRoots(root) {
		t.render(bw, top.node, top.label, "", "", cols)
	}
	if len(noPath.rows) > 0 {
		t.render(bw, noPath, noPath.name, "", "", cols)
	}
	return bw.Flush()
}

type labelled struct {
	node  *treeNode
	label string
}

// treeRoots finds the display roots: starting at "/", descend through
// directories that carry no rows and have a single child. If "/" itself
// branches without rows, each branch becomes its own root.
func treeRoots(root *treeNode) []labelled {
	if len(root.rows) > 0 || len(root.children) == 0 {
		if len(root.rows) == 0 {
			return nil
		}
		return []labelled{{root, "/"}}
	}
	if len(root.children) == 1 {
		n, label := collapse(root.children[0], "/"+root.children[0].name)
		return []labelled{{n, label}}
	}
	out := make([]labelled, 0, len(root.children))
	for _, c := range root.children {
		n, label := collapse(c, "/"+c.name)
		out = append(out, labelled{n, label})
	}
	return out
}

// collapse follows a chain of row-less single-child directories.
func collapse(n *treeNode, label string) (*treeNode, string) {
	for len(n.rows) == 0 && len(n.children) == 1 {
		n = n.children[0]
		if label == "/" {
			label += n.name
		} else {
			label += "/" + n.name
		}
	}
	return n, label
}

// render writes node n (labelled label) with the given prefixes and its
// children.
func (t *treeWriter) render(w *bufio.Writer, n *treeNode, label, first, rest string, cols []string) {
	label = sanitize(label)
	if len(n.rows) == 0 {
		w.WriteString(first + label + "\n")
	}
	for i, r := range n.rows {
		prefix := first
		if i > 0 {
			prefix = rest
		}
		w.WriteString(prefix + label)
		for _, c := range cols {
			w.WriteString(columnSep)
			w.WriteString(sanitize(t.f.text(c, r[c], "-")))
		}
		w.WriteByte('\n')
	}
	for i, c := range n.children {
		cn, cl := collapse(c, c.name)
		if i == len(n.children)-1 {
			t.render(w, cn, cl, rest+"└── ", rest+"    ", cols)
		} else {
			t.render(w, cn, cl, rest+"├── ", rest+"│   ", cols)
		}
	}
}
