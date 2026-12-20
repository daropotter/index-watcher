package watch

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/model"
)

// --- coalescer ---

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestCoalescer() (*coalescer, *clock, *[]RawEvent) {
	var out []RawEvent
	clk := &clock{t: time.Unix(1000, 0)}
	c := newCoalescer(time.Second, func(ev RawEvent) { out = append(out, ev) })
	c.now = clk.now
	c.manual = true
	return c, clk, &out
}

func ev(typ model.JobType, path string) RawEvent { return RawEvent{Type: typ, Path: path} }

func types(evs []RawEvent) []string {
	var s []string
	for _, e := range evs {
		s = append(s, string(e.Type)+":"+e.Path+"<"+e.OldPath)
	}
	return s
}

func TestCoalescer(t *testing.T) {
	c, clk, out := newTestCoalescer()
	c.handle(ev(model.JobModify, "/a"))
	c.handle(ev(model.JobModify, "/a"))
	c.handle(ev(model.JobModify, "/a"))
	c.handle(ev(model.JobModify, "/b"))
	if got := types(*out); !slices.Equal(got, []string{"modify:/a<", "modify:/b<"}) {
		t.Fatalf("leading modifies: %v", got)
	}
	clk.add(500 * time.Millisecond)
	c.flush(false)
	if len(*out) != 2 {
		t.Fatalf("flushed too early: %v", types(*out))
	}
	clk.add(600 * time.Millisecond)
	c.flush(false)
	if got := types(*out); !slices.Equal(got, []string{"modify:/a<", "modify:/b<", "modify:/a<"}) {
		t.Fatalf("trailing modify: %v", got)
	}
	// close_write supersedes a suppressed modify and resets the limit.
	c.handle(ev(model.JobModify, "/a"))
	c.handle(ev(model.JobCloseWrite, "/a"))
	c.handle(ev(model.JobModify, "/a"))
	clk.add(2 * time.Second)
	c.flush(false)
	c.flush(false)
	want := []string{"modify:/a<", "modify:/b<", "modify:/a<", "close_write:/a<", "modify:/a<"}
	if got := types(*out); !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if len(c.paths) != 0 {
		t.Fatalf("idle paths kept: %v", c.paths)
	}
}

func TestCoalescerDeleteAndMove(t *testing.T) {
	c, clk, out := newTestCoalescer()
	c.handle(ev(model.JobModify, "/a"))
	c.handle(ev(model.JobModify, "/a")) // suppressed
	c.handle(RawEvent{Type: model.JobMove, Path: "/b", OldPath: "/a"})
	c.handle(ev(model.JobModify, "/c"))
	c.handle(ev(model.JobModify, "/c")) // suppressed
	c.handle(ev(model.JobDelete, "/c"))
	c.handle(ev(model.JobAttrib, "/d"))
	clk.add(5 * time.Second)
	c.flush(false)
	want := []string{"modify:/a<", "move:/b</a", "modify:/b<", "modify:/c<", "delete:/c<", "attrib:/d<"}
	if got := types(*out); !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestCoalescerCloseFlushes(t *testing.T) {
	c, _, out := newTestCoalescer()
	c.handle(ev(model.JobModify, "/a"))
	c.handle(ev(model.JobModify, "/a"))
	c.close()
	c.handle(ev(model.JobCreate, "/x"))
	if got := types(*out); !slices.Equal(got, []string{"modify:/a<", "modify:/a<"}) {
		t.Fatalf("got %v", got)
	}
}

func TestCoalescerTimer(t *testing.T) {
	var mu sync.Mutex
	var out []RawEvent
	c := newCoalescer(30*time.Millisecond, func(e RawEvent) { mu.Lock(); out = append(out, e); mu.Unlock() })
	defer c.close()
	c.handle(ev(model.JobModify, "/a"))
	c.handle(ev(model.JobModify, "/a"))
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := len(out)
		mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("trailing modify not emitted by the timer (%d)", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// --- mover ---

func TestMover(t *testing.T) {
	m := newMover(50 * time.Millisecond)
	now := time.Unix(0, 0)
	if m.pollTimeout(now) != -1 {
		t.Fatal("timeout without pending moves")
	}
	m.add(ev(model.JobCreate, "/t/x"))
	m.from("1", "/t/a", "/t", nil, "inotify", now)
	m.add(ev(model.JobCreate, "/t/a"))
	m.from("2", "/t/b", "/t", nil, "inotify", now.Add(10*time.Millisecond))
	if got := types(m.drain()); !slices.Equal(got, []string{"create:/t/x<"}) {
		t.Fatalf("drain: %v", got)
	}
	if to := m.pollTimeout(now); to != 51 {
		t.Fatalf("poll timeout %d", to)
	}
	if old, ok := m.to("1", "/t/c", "/t", nil, "inotify"); !ok || old != "/t/a" {
		t.Fatalf("to: %q %v", old, ok)
	}
	if got := types(m.drain()); !slices.Equal(got, []string{"move:/t/c</t/a", "create:/t/a<"}) {
		t.Fatalf("after pairing: %v", got)
	}
	if _, ok := m.to("9", "/t/in", "/t", nil, "inotify"); ok {
		t.Fatal("paired an unknown cookie")
	}
	if len(m.drain()) != 0 {
		t.Fatal("move-in overtook the pending move")
	}
	x := m.expire(now.Add(70 * time.Millisecond))
	if len(x) != 1 || x[0].cookie != "2" {
		t.Fatalf("expired: %+v", x)
	}
	got := m.drain()
	if !slices.Equal(types(got), []string{"move:</t/b", "move:/t/in<"}) {
		t.Fatalf("after expiry: %v", types(got))
	}
	// The indexer must not read an expired "moved from" as a move out of
	// the trees: its destination was not seen.
	if got[0].Reason != model.ReasonDestinationUnknown || got[1].Reason != "" {
		t.Fatalf("reasons %q, %q", got[0].Reason, got[1].Reason)
	}
}

// --- fanotify parser ---

func fidRecord(typ uint8, fsid [2]int32, htype int32, handle []byte, name string) []byte {
	ne := binary.NativeEndian
	n := fanInfoHeaderLen + fanFsidLen + fanHandleHdrLen + len(handle)
	if name != "" {
		n += len(name) + 1
	}
	pad := (4 - n%4) % 4
	b := make([]byte, n+pad)
	b[0] = typ
	ne.PutUint16(b[2:], uint16(len(b)))
	ne.PutUint32(b[4:], uint32(fsid[0]))
	ne.PutUint32(b[8:], uint32(fsid[1]))
	ne.PutUint32(b[12:], uint32(len(handle)))
	ne.PutUint32(b[16:], uint32(htype))
	copy(b[20:], handle)
	copy(b[20+len(handle):], name)
	return b
}

func fanEventBytes(mask uint64, pid int32, recs ...[]byte) []byte {
	ne := binary.NativeEndian
	n := fanMetadataLen
	for _, r := range recs {
		n += len(r)
	}
	b := make([]byte, fanMetadataLen, n)
	ne.PutUint32(b[0:], uint32(n))
	b[4] = fanMetadataVersion
	ne.PutUint16(b[6:], fanMetadataLen)
	ne.PutUint64(b[8:], mask)
	ne.PutUint32(b[16:], ^uint32(0)) // FAN_NOFD
	ne.PutUint32(b[20:], uint32(pid))
	for _, r := range recs {
		b = append(b, r...)
	}
	return b
}

func TestParseFanotify(t *testing.T) {
	fsid := [2]int32{7, -3}
	buf := fanEventBytes(0x100, 55, fidRecord(fanInfoDFIDName, fsid, 1, []byte{1, 2, 3, 4, 5, 6, 7, 8}, "name.txt"))
	buf = append(buf, fanEventBytes(0x10000000, 56,
		fidRecord(fanInfoOldDFIDNam, fsid, 1, []byte{9, 9, 9, 9}, "old"),
		fidRecord(fanInfoNewDFIDNam, fsid, 1, []byte{8, 8, 8, 8}, "new"),
		fidRecord(99, fsid, 1, nil, ""), // unknown record type: skipped
	)...)
	buf = append(buf, fanEventBytes(0x400, 57, fidRecord(fanInfoDFIDName, fsid, 2, []byte{1, 1, 1, 1}, "."))...)
	evs, err := parseFanotify(buf)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 3 {
		t.Fatalf("%d events", len(evs))
	}
	e := evs[0]
	if e.mask != 0x100 || e.pid != 55 || e.fd != -1 || len(e.records) != 1 {
		t.Fatalf("event 0: %+v", e)
	}
	r := e.record(fanInfoDFIDName)
	if r == nil || r.name != "name.txt" || r.fsid != fanFsid(fsid) || r.handleType != 1 || len(r.handle) != 8 {
		t.Fatalf("record: %+v", r)
	}
	if o, n := evs[1].record(fanInfoOldDFIDNam), evs[1].record(fanInfoNewDFIDNam); o == nil || n == nil || o.name != "old" || n.name != "new" || len(evs[1].records) != 2 {
		t.Fatalf("rename records: %+v", evs[1].records)
	}
	if r := evs[2].record(fanInfoDFIDName); r.name != "." || r.handleKey() == evs[0].records[0].handleKey() {
		t.Fatalf("self record: %+v", r)
	}
	// Same handle, same key.
	a, b := fanRecord{fsid: fsid, handleType: 1, handle: []byte{1}}, fanRecord{fsid: fsid, handleType: 1, handle: []byte{1}}
	if a.handleKey() != b.handleKey() {
		t.Fatal("handle keys differ")
	}

	for name, bad := range map[string][]byte{
		"short header": buf[:10],
		"truncated":    buf[:len(buf)-3],
		"bad version":  func() []byte { c := slices.Clone(buf); c[4] = 2; return c }(),
		"bad record len": func() []byte {
			c := slices.Clone(buf)
			binary.NativeEndian.PutUint16(c[fanMetadataLen+2:], 2)
			return c
		}(),
		"no name nul": fanEventBytes(1, 1, func() []byte {
			r := fidRecord(fanInfoDFIDName, fsid, 1, []byte{1, 2, 3, 4}, "abc")
			for i := 24; i < len(r); i++ {
				r[i] = 'x'
			}
			return r
		}()),
		"huge handle": fanEventBytes(1, 1, func() []byte {
			r := fidRecord(fanInfoDFID, fsid, 1, []byte{1, 2, 3, 4}, "")
			binary.NativeEndian.PutUint32(r[12:], 4096)
			return r
		}()),
	} {
		if _, err := parseFanotify(bad); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestJoinPath(t *testing.T) {
	for _, c := range [][3]string{{"/a", "b", "/a/b"}, {"/", "b", "/b"}, {"/a", "", "/a"}, {"/a", ".", "/a"}} {
		if got := joinPath(c[0], c[1]); got != c[2] {
			t.Errorf("joinPath(%q, %q) = %q", c[0], c[1], got)
		}
	}
}

// --- persistence ---

func TestIdentitiesRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), TreesFileName)
	ids, err := loadIdentities(p)
	if err != nil || len(ids) != 0 {
		t.Fatalf("missing file: %v %v", ids, err)
	}
	ids["/a"] = model.MountIdentity{MountPoint: "/", FSType: "ext4", Source: "/dev/sda1"}
	if err := saveIdentities(p, ids); err != nil {
		t.Fatal(err)
	}
	got, err := loadIdentities(p)
	if err != nil || got["/a"] != ids["/a"] {
		t.Fatalf("round trip: %v %v", got, err)
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v %v", fi.Mode(), err)
	}
	if err := os.WriteFile(p, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadIdentities(p); err == nil {
		t.Fatal("corrupt file accepted")
	}
	// No temporary files are left behind.
	ents, _ := os.ReadDir(filepath.Dir(p))
	if len(ents) != 1 {
		t.Fatalf("dir: %v", ents)
	}
}

func TestControlRequests(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	if err := RequestResetMount(cfg, "relative"); err == nil {
		t.Fatal("relative path accepted")
	}
	if err := RequestResetMount(cfg, "/data/caf\xe9"); err == nil {
		t.Fatal("non-UTF-8 path accepted (JSON would mangle it)")
	}
	if err := RequestResetMount(cfg, "/data/tree/"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ControlDir(cfg), "junk.json"), []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ControlDir(cfg), ".partial"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	names, reqs, err := readControlRequests(ControlDir(cfg))
	if err != nil || len(names) != 2 {
		t.Fatalf("%v %v", names, err)
	}
	var good *controlRequest
	for i := range names {
		if names[i] == "junk.json" {
			if reqs[i] != nil {
				t.Fatal("junk parsed")
			}
		} else {
			good = reqs[i]
		}
	}
	if good == nil || good.Op != opResetMount || good.Tree != "/data/tree" {
		t.Fatalf("request: %+v", good)
	}
}

func TestReadStatusMissing(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	if _, err := ReadStatus(cfg); err == nil {
		t.Fatal("no error for a missing status file")
	}
}
