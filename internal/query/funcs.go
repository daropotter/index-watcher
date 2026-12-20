package query

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"os/user"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"modernc.org/sqlite"

	"github.com/daropotter/index-watcher/internal/model"
)

// st_mode file type bits.
const (
	sIFMT   uint32 = 0o170000
	sIFSOCK uint32 = 0o140000
	sIFLNK  uint32 = 0o120000
	sIFREG  uint32 = 0o100000
	sIFBLK  uint32 = 0o060000
	sIFDIR  uint32 = 0o040000
	sIFCHR  uint32 = 0o020000
	sIFIFO  uint32 = 0o010000
)

// FormatPerms renders a full st_mode like ls -l: "-rw-r--r--", "drwxr-sr-t".
func FormatPerms(mode uint32) string {
	var b [10]byte
	switch mode & sIFMT {
	case sIFDIR:
		b[0] = 'd'
	case sIFLNK:
		b[0] = 'l'
	case sIFIFO:
		b[0] = 'p'
	case sIFSOCK:
		b[0] = 's'
	case sIFCHR:
		b[0] = 'c'
	case sIFBLK:
		b[0] = 'b'
	case sIFREG:
		b[0] = '-'
	default:
		b[0] = '?'
	}
	const rwx = "rwxrwxrwx"
	for i := 0; i < 9; i++ {
		if mode&(1<<(8-i)) != 0 {
			b[i+1] = rwx[i]
		} else {
			b[i+1] = '-'
		}
	}
	special := func(i int, bit uint32, lower, upper byte) {
		if mode&bit == 0 {
			return
		}
		if b[i] == 'x' {
			b[i] = lower
		} else {
			b[i] = upper
		}
	}
	special(3, 0o4000, 's', 'S')
	special(6, 0o2000, 's', 'S')
	special(9, 0o1000, 't', 'T')
	return string(b[:])
}

// ChangeString renders a change mask as comma-separated names in bit order
// ("content,mode"); unknown bits are ignored.
func ChangeString(mask uint32) string {
	var parts []string
	for _, c := range model.ChangeNames {
		if mask&c.Bit != 0 {
			parts = append(parts, c.Name)
		}
	}
	return strings.Join(parts, ",")
}

// Inode flags (FS_IOC_GETFLAGS) in lsattr order.
var flagLetters = []struct {
	bit    uint32
	letter byte
}{
	{0x00000001, 's'}, // secure deletion
	{0x00000002, 'u'}, // undelete
	{0x00000008, 'S'}, // synchronous updates
	{0x00010000, 'D'}, // synchronous directory updates
	{0x00000010, 'i'}, // immutable
	{0x00000020, 'a'}, // append only
	{0x00000040, 'd'}, // no dump
	{0x00000080, 'A'}, // no atime
	{0x00000004, 'c'}, // compression requested
	{0x00000800, 'E'}, // encrypted
	{0x00004000, 'j'}, // journaled data
	{0x00001000, 'I'}, // indexed directory
	{0x00008000, 't'}, // no tail merging
	{0x00020000, 'T'}, // top of directory hierarchy
	{0x00080000, 'e'}, // extents
	{0x00800000, 'C'}, // no copy-on-write
	{0x02000000, 'x'}, // DAX
	{0x40000000, 'F'}, // casefold
	{0x10000000, 'N'}, // inline data
	{0x20000000, 'P'}, // project hierarchy
	{0x00100000, 'V'}, // verity
	{0x00000400, 'm'}, // don't compress
}

// FlagLetters renders inode flags as the letters lsattr uses for the set
// flags only (e.g. "ie"); "" when none is set.
func FlagLetters(flags uint32) string {
	var b []byte
	for _, f := range flagLetters {
		if flags&f.bit != 0 {
			b = append(b, f.letter)
		}
	}
	return string(b)
}

// Ext returns the lowercase extension of a file name without the dot, or ""
// if it has none. Leading dots do not start an extension (".bashrc" has
// none, ".config.json" has "json").
func Ext(name string) string {
	base := strings.TrimLeft(name, ".")
	i := strings.LastIndexByte(base, '.')
	if i < 0 || i == len(base)-1 {
		return ""
	}
	return strings.ToLower(base[i+1:])
}

// XattrNames returns the sorted, comma-separated names of a stored xattr
// JSON object ({"name": "base64"}); "" for empty or invalid input.
func XattrNames(js string) string {
	if js == "" {
		return ""
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(js), &m); err != nil {
		return ""
	}
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	slices.Sort(names)
	return strings.Join(names, ",")
}

// nameCache resolves uids/gids to names with a time-limited cache.
type nameCache struct {
	mu      sync.Mutex
	entries map[uint32]nameEntry
	resolve func(id uint32) (string, bool)
}

type nameEntry struct {
	name string
	at   time.Time
}

const nameCacheTTL = time.Minute

func (c *nameCache) get(id uint32) string {
	now := time.Now()
	c.mu.Lock()
	if e, ok := c.entries[id]; ok && now.Sub(e.at) < nameCacheTTL {
		c.mu.Unlock()
		return e.name
	}
	c.mu.Unlock()
	name, ok := c.resolve(id)
	if !ok {
		name = strconv.FormatUint(uint64(id), 10)
	}
	c.mu.Lock()
	if len(c.entries) > 10000 {
		clear(c.entries)
	}
	c.entries[id] = nameEntry{name: name, at: now}
	c.mu.Unlock()
	return name
}

var (
	userNames = &nameCache{entries: map[uint32]nameEntry{}, resolve: func(id uint32) (string, bool) {
		u, err := user.LookupId(strconv.FormatUint(uint64(id), 10))
		if err != nil {
			return "", false
		}
		return u.Username, true
	}}
	groupNames = &nameCache{entries: map[uint32]nameEntry{}, resolve: func(id uint32) (string, bool) {
		g, err := user.LookupGroupId(strconv.FormatUint(uint64(id), 10))
		if err != nil {
			return "", false
		}
		return g.Name, true
	}}
)

// UserName resolves a uid to a user name (cached); the number if unknown.
func UserName(uid uint32) string { return userNames.get(uid) }

// GroupName resolves a gid to a group name (cached); the number if unknown.
func GroupName(gid uint32) string { return groupNames.get(gid) }

// LookupUser resolves a user name to its uid.
func LookupUser(name string) (uint32, bool) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseUint(u.Uid, 10, 32)
	return uint32(n), err == nil
}

// LookupGroup resolves a group name to its gid.
func LookupGroup(name string) (uint32, bool) {
	g, err := user.LookupGroup(name)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseUint(g.Gid, 10, 32)
	return uint32(n), err == nil
}

// FoldLower lower-cases every Unicode letter of s (the case folding of the
// "~~" operator). Unlike strings.ToLower it keeps bytes that are not valid
// UTF-8 unchanged, so file names that are not UTF-8 still match patterns
// containing the same bytes.
func FoldLower(s string) string {
	// Fast path: lower-case ASCII needs no copy.
	plain := true
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= utf8.RuneSelf || ('A' <= c && c <= 'Z') {
			plain = false
			break
		}
	}
	if plain {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && n == 1 {
			b.WriteByte(s[i])
		} else {
			b.WriteRune(unicode.ToLower(r))
		}
		i += n
	}
	return b.String()
}

// regexCache holds compiled patterns for the regexp() SQL function.
var regexCache = struct {
	sync.Mutex
	m map[string]*regexp.Regexp
}{m: map[string]*regexp.Regexp{}}

const regexCacheMax = 256

func cachedRegexp(pattern string) (*regexp.Regexp, error) {
	regexCache.Lock()
	re, ok := regexCache.m[pattern]
	regexCache.Unlock()
	if ok {
		return re, nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	regexCache.Lock()
	if len(regexCache.m) >= regexCacheMax {
		clear(regexCache.m)
	}
	regexCache.m[pattern] = re
	regexCache.Unlock()
	return re, nil
}

func argString(v driver.Value) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case []byte:
		return string(x), true
	case int64:
		return strconv.FormatInt(x, 10), true
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64), true
	}
	return "", false
}

func argInt(v driver.Value) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case float64:
		return int64(x), true
	case string:
		n, err := strconv.ParseInt(x, 10, 64)
		return n, err == nil
	}
	return 0, false
}

type scalarFunc struct {
	name          string
	nargs         int32
	deterministic bool
	fn            func(args []driver.Value) (driver.Value, error)
}

var scalarFuncs = []scalarFunc{
	{"regexp", 2, true, func(a []driver.Value) (driver.Value, error) {
		pat, ok1 := argString(a[0])
		text, ok2 := argString(a[1])
		if !ok1 || !ok2 {
			return nil, nil
		}
		re, err := cachedRegexp(pat)
		if err != nil {
			return nil, fmt.Errorf("regexp: %w", err)
		}
		if re.MatchString(text) {
			return int64(1), nil
		}
		return int64(0), nil
	}},
	{"iw_lower", 1, true, func(a []driver.Value) (driver.Value, error) {
		s, ok := argString(a[0])
		if !ok {
			return nil, nil
		}
		return FoldLower(s), nil
	}},
	{"iw_ext", 1, true, func(a []driver.Value) (driver.Value, error) {
		s, ok := argString(a[0])
		if !ok {
			return nil, nil
		}
		return Ext(s), nil
	}},
	{"iw_perms", 1, true, func(a []driver.Value) (driver.Value, error) {
		n, ok := argInt(a[0])
		if !ok {
			return nil, nil
		}
		return FormatPerms(uint32(n)), nil
	}},
	{"iw_change", 1, true, func(a []driver.Value) (driver.Value, error) {
		n, ok := argInt(a[0])
		if !ok {
			return nil, nil
		}
		return ChangeString(uint32(n)), nil
	}},
	{"iw_flags", 1, true, func(a []driver.Value) (driver.Value, error) {
		n, ok := argInt(a[0])
		if !ok {
			return nil, nil
		}
		return FlagLetters(uint32(n)), nil
	}},
	{"iw_xattr_names", 1, true, func(a []driver.Value) (driver.Value, error) {
		s, ok := argString(a[0])
		if !ok {
			return nil, nil
		}
		return XattrNames(s), nil
	}},
	{"iw_user", 1, false, func(a []driver.Value) (driver.Value, error) {
		n, ok := argInt(a[0])
		if !ok {
			return nil, nil
		}
		return UserName(uint32(n)), nil
	}},
	{"iw_group", 1, false, func(a []driver.Value) (driver.Value, error) {
		n, ok := argInt(a[0])
		if !ok {
			return nil, nil
		}
		return GroupName(uint32(n)), nil
	}},
}

var (
	registerOnce sync.Once
	registerErr  error
)

// Register registers the SQL functions used by compiled expressions and the
// engine (regexp, iw_lower, iw_ext, iw_perms, iw_change, iw_flags, iw_xattr_names,
// iw_user, iw_group) with the modernc SQLite driver. It is idempotent.
//
// The driver only installs functions on connections opened after
// registration, so Register also runs from this package's init: any binary
// that links this package has the functions on every connection.
func Register() error {
	registerOnce.Do(func() {
		for _, f := range scalarFuncs {
			fn := f.fn
			impl := func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
				return fn(args)
			}
			var err error
			if f.deterministic {
				err = sqlite.RegisterDeterministicScalarFunction(f.name, f.nargs, impl)
			} else {
				err = sqlite.RegisterScalarFunction(f.name, f.nargs, impl)
			}
			if err != nil {
				registerErr = fmt.Errorf("register SQL function %s: %w", f.name, err)
				return
			}
		}
	})
	return registerErr
}

func init() {
	// Errors are reported again by explicit Register calls.
	_ = Register()
}
