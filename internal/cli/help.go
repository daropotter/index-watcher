package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/daropotter/index-watcher/internal/engine"
)

// fieldGroups orders the field reference in 'find --help'.
var fieldGroups = []struct {
	title  string
	fields []string
}{
	{"names", []string{"path", "name", "dir", "ext", "tree", "target"}},
	{"type and size", []string{"kind", "type", "size"}},
	{"ownership", []string{"mode", "perms", "uid", "gid", "user", "group", "flags", "xattr"}},
	{"times", []string{"modified", "changed", "accessed", "created", "first_seen", "deleted", "valid_from", "valid_to"}},
	{"identity", []string{"inode", "dev", "nlink", "entry", "version", "versions", "status", "change"}},
	{"content (only files you can read)", []string{"hash", "hash_algo", "thumb"}},
	{"events (changes, history)", []string{"event", "time", "old_path", "source"}},
}

// fieldReference renders the field list with types, wrapped at ~78 columns.
func fieldReference() string {
	types := engine.FieldTypes()
	known := engine.FieldNames(engine.OpHistory)
	var b strings.Builder
	listed := map[string]bool{}
	for _, g := range fieldGroups {
		var items []string
		for _, f := range g.fields {
			if !slices.Contains(known, f) {
				continue
			}
			listed[f] = true
			items = append(items, fmt.Sprintf("%s (%s)", f, types[f]))
		}
		if len(items) > 0 {
			writeWrapped(&b, "  "+g.title+": ", items)
		}
	}
	var rest []string
	for _, f := range known {
		if !listed[f] {
			rest = append(rest, fmt.Sprintf("%s (%s)", f, types[f]))
		}
	}
	if len(rest) > 0 {
		writeWrapped(&b, "  other: ", rest)
	}
	return b.String()
}

func writeWrapped(b *strings.Builder, prefix string, items []string) {
	const width = 78
	indent := strings.Repeat(" ", 4)
	line := prefix
	for i, it := range items {
		sep := ", "
		if i == len(items)-1 {
			sep = ""
		}
		if len(line)+len(it)+len(sep) > width && strings.TrimSpace(line) != strings.TrimSpace(prefix) {
			b.WriteString(strings.TrimRight(line, " ") + "\n")
			line = indent
		}
		line += it + sep
	}
	b.WriteString(line + "\n")
}

func findHelp() string {
	return `Search the index. Without PATH all trees are searched; with PATH only the
subtree below it (relative paths are resolved against the current
directory, symlinks to the real paths the index records; a path the index
does not know is an error). Filters combine with AND. By default the current state of live
entries is searched; --deleted includes deleted entries, --only-deleted
shows only them, --versions searches every historical version.

Shortcut filters:
  --name GLOB, --iname GLOB      name glob (* ? [...]), case-sensitive / not
  --ext jpg,png                  extensions
  --type file|dir|symlink|...    kind (f, d, l also work)
  --size A..B, --min-size, --max-size
                                 sizes: 4096, 10K, 1.5MiB, 2GB (K/M/G = 1024^n,
                                 KB/MB/GB = 1000^n); either side of A..B may
                                 be empty
  --modified A..B, --created A..B, --since T, --until T
                                 times: 2026-01-01, 2026-01-01T12:00, RFC 3339,
                                 now, today, yesterday, 7d / 2h (= that long
                                 ago), @1735689600; a date covers the whole day.
                                 A single --modified/--created date matches
                                 that day; a single 7d, 2h or now means "at
                                 or after" (like --since)
  --user U, --group G            owner name or id
  --hash H                       content hash

Expressions (--where):
  comparison   FIELD OP VALUE      ops: = != < <= > >=
               FIELD ~ GLOB        glob match (!~ negated, ~~ case-insensitive,
                                   for all Unicode letters)
               FIELD =~ REGEX      regular expression (!=~ negated)
               FIELD in (V, ...)   FIELD not in (...)
               FIELD between A and B
               FIELD is null       FIELD is not null
  combine      and, or, not, ( )   ("and" is required; it is not implicit);
                                   repeated --where values are ANDed
  values       numbers with size units, times as above, 'quoted strings'
               ("double" works too, backslash escapes) or bare words;
               modes as octal (0644) or symbolic (-rw-r--r--)
  Values are interpreted by the field's type, e.g. size > 10MB,
  modified >= 2026-01-01, kind = dir, perms ~ '*w?', user = alice.

Fields (for --where, --sort and -f/--fields):
` + fieldReference() + `
Default output fields: ` + strings.Join(engine.DefaultFields(engine.OpFind), ", ") + `.
Using a content field anywhere (filter, sort or output) hides files you
cannot read instead of showing them without the value.`
}

const findExamples = `  # large videos changed in the last week
  index-watcher find /srv/media --ext mp4,mkv --min-size 1G --since 7d

  # files of alice that are world-writable
  index-watcher find --user alice --type file --where "perms ~ '*w?'"

  # everything deleted below a directory since January, with deletion time
  index-watcher find /srv/data --only-deleted --where "deleted >= 2026-01-01" -f +deleted

  # images without a thumbnail, as JSON
  index-watcher find --iname '*.jpg' --where "thumb = false" -o json

  # biggest files first, human sizes, custom columns
  index-watcher find /srv/data --type f --sort -size --limit 20 -f size,modified,user,path

  # any historical version that was ever larger than 1 GiB
  index-watcher find --versions --min-size 1GiB -f version,valid_from,size,path

  # custom line format
  index-watcher find --name '*.pdf' --template '{{.modified}}  {{.path}}'`

// localZoneName returns the IANA name of the local time zone (sent to the
// daemon so date literals mean the caller's local time), or "" if unknown
// or not loadable.
func localZoneName() string {
	name := rawLocalZoneName()
	if name == "" || name == "Local" {
		return ""
	}
	if _, err := time.LoadLocation(name); err != nil {
		return ""
	}
	return name
}

func rawLocalZoneName() string {
	if tz := os.Getenv("TZ"); tz != "" {
		tz = strings.TrimPrefix(tz, ":")
		if filepath.IsAbs(tz) {
			if i := strings.Index(tz, "zoneinfo/"); i >= 0 {
				return tz[i+len("zoneinfo/"):]
			}
			return ""
		}
		return tz
	}
	target, err := os.Readlink("/etc/localtime")
	if err != nil {
		if b, err := os.ReadFile("/etc/timezone"); err == nil {
			return strings.TrimSpace(string(b))
		}
		return ""
	}
	if i := strings.Index(target, "zoneinfo/"); i >= 0 {
		return target[i+len("zoneinfo/"):]
	}
	return ""
}
