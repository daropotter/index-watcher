package watch

import (
	"fmt"
	"strings"

	"github.com/daropotter/index-watcher/internal/model"
)

// want describes an expected job.
type want struct {
	typ     model.JobType
	path    string
	oldPath string
	reason  string // substring, for rescans
}

func (w want) String() string {
	return fmt.Sprintf("%s %q old=%q", w.typ, w.path, w.oldPath)
}

func (w want) match(j model.Job) bool {
	return j.Type == w.typ && j.Path == w.path && j.OldPath == w.oldPath &&
		(w.reason == "" || strings.Contains(j.Reason, w.reason))
}

func fmtJobs(js []model.Job) string {
	var b strings.Builder
	for _, j := range js {
		fmt.Fprintf(&b, "\n  %s %s %q old=%q src=%s reason=%q", j.ID, j.Type, j.Path, j.OldPath, j.Source, j.Reason)
	}
	return b.String()
}

// isSubsequence reports whether ws match jobs in this order (other jobs
// may be interleaved).
func isSubsequence(js []model.Job, ws []want) bool {
	i := 0
	for _, j := range js {
		if i < len(ws) && ws[i].match(j) {
			i++
		}
	}
	return i == len(ws)
}
