//go:build linux

package indexer

import (
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/model"
	"github.com/daropotter/index-watcher/internal/mounts"
)

// Regression tests for mount identity and file identity on real mounts
// (DESIGN §6.4, §7.2, §7.5). They need root.

// realMountsIndexer replaces the indexer of e by one that uses the real
// mounts.CheckTree.
func realMountsIndexer(t *testing.T, e *env) {
	t.Helper()
	ix, err := NewWithOptions(e.cfg, e.st, slog.New(slog.NewTextHandler(io.Discard, nil)), Options{
		Queue: e.q, Writer: e.w, CheckTree: mounts.CheckTree,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.ix = ix
}

func mountTmpfs(t *testing.T, source, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount(source, dir, "tmpfs", 0, "size=4m"); err != nil {
		t.Skipf("tmpfs: %v", err)
	}
	t.Cleanup(func() { unix.Unmount(dir, unix.MNT_DETACH) })
}

func inodeOf(t *testing.T, p string) uint64 {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Lstat(p, &st); err != nil {
		t.Fatal(err)
	}
	return st.Ino
}

// Anonymous device numbers are recycled: after tree A's tmpfs is unmounted,
// tree B's new tmpfs gets the same st_dev and colliding inode numbers. The
// entries of the offline tree A must never be taken for moved files of B.
func TestOfflineTreeEntriesNotMatchedByRecycledDev(t *testing.T) {
	requireRoot(t)
	var rootB string
	e := newEnv(t, func(c *config.Config) {
		rootB = filepath.Join(filepath.Dir(c.Trees[0].Path), "treeB")
		os.Mkdir(rootB, 0o755)
		c.Trees = append(c.Trees, config.Tree{Path: rootB})
	})
	realMountsIndexer(t, e)
	mountTmpfs(t, "tmpfs", e.root)
	e.write("photos/2019/img.jpg", "A's data")
	e.rescan("")
	e.live("photos/2019/img.jpg")
	var stA syscall.Stat_t
	syscall.Lstat(e.p("photos"), &stA)

	if err := unix.Unmount(e.root, 0); err != nil {
		t.Fatal(err)
	}
	mountTmpfs(t, "tmpfs", rootB)
	if err := os.MkdirAll(filepath.Join(rootB, "build", "out"), 0o755); err != nil {
		t.Fatal(err)
	}
	var stB syscall.Stat_t
	syscall.Lstat(filepath.Join(rootB, "build"), &stB)
	if stA.Dev != stB.Dev || stA.Ino != stB.Ino {
		t.Skipf("no dev/inode collision (A %d/%d, B %d/%d)", stA.Dev, stA.Ino, stB.Dev, stB.Ino)
	}
	e.run(e.jobAbs(model.JobRescan, rootB))

	for _, rel := range []string{"", "photos", "photos/2019", "photos/2019/img.jpg"} {
		if r := e.entry(rel); r == nil || r.deleted {
			t.Errorf("entry %q of offline tree A lost; events: %v", rel, e.eventsOf(model.EventMove, model.EventDelete))
		}
	}
	if n := e.count(`SELECT COUNT(*) FROM events WHERE type = ?`, model.EventMove); n != 0 {
		t.Errorf("%d move events: %v", n, e.eventsOf(model.EventMove))
	}
}

// The same filesystem mounted again with another anonymous st_dev (here an
// overlay, as after a reboot): the entries are remapped, not replaced.
func TestRemountWithNewDevRemapsEntries(t *testing.T) {
	requireRoot(t)
	e := newEnv(t)
	backing := filepath.Join(filepath.Dir(e.root), "backing")
	os.Mkdir(backing, 0o755)
	mountTmpfs(t, "tmpfs", backing)
	for _, d := range []string{"lower", "upper", "work"} {
		os.Mkdir(filepath.Join(backing, d), 0o755)
	}
	opts := "lowerdir=" + filepath.Join(backing, "lower") + ",upperdir=" + filepath.Join(backing, "upper") +
		",workdir=" + filepath.Join(backing, "work")
	if err := unix.Mount("overlay", e.root, "overlay", 0, opts); err != nil {
		t.Skipf("overlay: %v", err)
	}
	t.Cleanup(func() { unix.Unmount(e.root, unix.MNT_DETACH) })
	e.write("dir/a.txt", "a")
	e.write("b.txt", "b")
	e.rescan("")
	before := e.live("dir/a.txt")
	var st1 unix.Stat_t
	unix.Stat(e.root, &st1)

	if err := unix.Unmount(e.root, 0); err != nil {
		t.Fatal(err)
	}
	// Occupy the next anonymous device number, so that the remount gets
	// another one.
	mountTmpfs(t, "tmpfs", filepath.Join(filepath.Dir(e.root), "occupy"))
	if err := unix.Mount("overlay", e.root, "overlay", 0, opts); err != nil {
		t.Fatal(err)
	}
	var st2 unix.Stat_t
	unix.Stat(e.root, &st2)
	if st1.Dev == st2.Dev {
		t.Skip("device number did not change")
	}

	// A live job first (it must not see "replaced" entries), then a rescan.
	e.run(e.job(model.JobAttrib, "dir"))
	e.rescan("")
	after := e.live("dir/a.txt")
	if after.id != before.id || after.versions != before.versions {
		t.Errorf("dir/a.txt: entry %d (%d versions) -> %d (%d versions)", before.id, before.versions, after.id, after.versions)
	}
	if n := e.count(`SELECT COUNT(*) FROM events WHERE type IN (?, ?)`, model.EventDelete, model.EventCreate); n != 4 {
		t.Errorf("%d create/delete events, want the 4 initial creations: %v", n, e.eventsOf())
	}
	if n := e.count(`SELECT COUNT(*) FROM entries WHERE deleted_ns IS NULL AND dev <> ?`, int64(st2.Dev)); n != 0 {
		t.Errorf("%d live entries not remapped to the new device", n)
	}
}

// The bind mount at the tree root is replaced by a bind mount of another
// (empty) directory of the same filesystem: the tree is offline ("mount
// changed"), its index is kept.
func TestReplacedBindMountIsOffline(t *testing.T) {
	requireRoot(t)
	e := newEnv(t)
	disk := filepath.Join(filepath.Dir(e.root), "disk")
	os.Mkdir(disk, 0o755)
	mountTmpfs(t, "bindtestdisk", disk)
	os.MkdirAll(filepath.Join(disk, "data", "sub"), 0o755)
	os.WriteFile(filepath.Join(disk, "data", "sub", "f.txt"), []byte("x"), 0o644)
	os.Mkdir(filepath.Join(disk, "empty"), 0o755)
	if err := unix.Mount(filepath.Join(disk, "data"), e.root, "", unix.MS_BIND, ""); err != nil {
		t.Skipf("bind: %v", err)
	}
	t.Cleanup(func() { unix.Unmount(e.root, unix.MNT_DETACH) })
	realMountsIndexer(t, e)
	e.rescan("")
	e.live("sub/f.txt")
	if id := e.tree().Identity; id == nil || id.Root != "/data" {
		t.Fatalf("recorded identity %+v", id)
	}

	if err := unix.Unmount(e.root, 0); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount(filepath.Join(disk, "empty"), e.root, "", unix.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	e.rescan("")
	e.live("sub/f.txt")
	if ts := e.tree(); ts.State != model.TreeOffline || !strings.Contains(ts.StateReason, "mount changed") {
		t.Errorf("tree state %q (%s)", ts.State, ts.StateReason)
	}
	if n := e.count(`SELECT COUNT(*) FROM events WHERE type = ?`, model.EventDelete); n != 0 {
		t.Errorf("%d delete events", n)
	}
}

// mkfsExt4 mounts a fresh ext4 image at dir.
func mkfsExt4(t *testing.T, dir string) {
	t.Helper()
	requireRoot(t)
	img := filepath.Join(t.TempDir(), "fs.img")
	if err := os.WriteFile(img, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(img, 32<<20); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("mkfs.ext4", "-q", "-F", img).CombinedOutput(); err != nil {
		t.Skipf("mkfs.ext4: %v %s", err, out)
	}
	if out, err := exec.Command("mount", "-o", "loop", img, dir).CombinedOutput(); err != nil {
		t.Skipf("mount: %v %s", err, out)
	}
	t.Cleanup(func() { exec.Command("umount", "-l", dir).Run() })
}

// A file deleted while no events reached the indexer, and an unrelated new
// file that got the freed inode: the rescan records a deletion and a
// creation, not a move (birth times differ).
func TestInodeReuseIsNotAMove(t *testing.T) {
	e := newEnv(t)
	mkfsExt4(t, e.root)
	e.write("a.txt", "the old file")
	e.rescan("")
	ino := inodeOf(t, e.p("a.txt"))
	oldID := e.live("a.txt").id

	e.remove("a.txt")
	e.write("z.txt", "a completely unrelated new file")
	if inodeOf(t, e.p("z.txt")) != ino {
		t.Skip("inode was not reused")
	}
	e.rescan("")
	if z := e.live("z.txt"); z.id == oldID {
		t.Fatalf("z.txt recorded as a move of a.txt; events: %v", e.eventsOf())
	}
	e.gone("a.txt")
	if n := e.count(`SELECT COUNT(*) FROM events WHERE type = ? AND path = ?`, model.EventDelete, e.p("a.txt")); n != 1 {
		t.Errorf("deletion of a.txt not recorded: %v", e.eventsOf())
	}
}

// renameat2(RENAME_EXCHANGE) is reported as two renames; both entries keep
// their history and describe the right files.
func TestRenameExchange(t *testing.T) {
	e := newEnv(t)
	e.write("a", "AAA")
	e.write("b", "BBBBBB")
	e.write("d1/x", "in d1")
	e.write("d2/y", "in d2")
	e.rescan("")
	idA, idB := e.live("a").id, e.live("b").id
	idD1, idX := e.live("d1").id, e.live("d1/x").id
	for _, pair := range [][2]string{{"a", "b"}, {"d1", "d2"}} {
		if err := unix.Renameat2(unix.AT_FDCWD, e.p(pair[0]), unix.AT_FDCWD, e.p(pair[1]), unix.RENAME_EXCHANGE); err != nil {
			t.Skipf("RENAME_EXCHANGE: %v", err)
		}
	}
	e.run(e.move(e.p("a"), e.p("b")), e.move(e.p("b"), e.p("a")),
		dirMove(e, "d1", "d2"), dirMove(e, "d2", "d1"))

	if a, b := e.live("a"), e.live("b"); a.id != idB || b.id != idA || a.hash != sha("BBBBBB") || b.hash != sha("AAA") {
		t.Errorf("after exchange: a=%+v b=%+v (entries a=%d b=%d)", a, b, idA, idB)
	}
	if d2, x := e.live("d2"), e.live("d2/x"); d2.id != idD1 || x.id != idX {
		t.Errorf("d1 (entry %d, child %d) not at d2: %+v %+v", idD1, idX, d2, x)
	}
	e.live("d1/y")
	e.gone("d1/x")
	if n := e.count(`SELECT COUNT(*) FROM events WHERE type = ?`, model.EventDelete); n != 0 {
		t.Errorf("%d delete events: %v", n, e.eventsOf())
	}
}

// Setting only the atime (touch -a, backup tools restoring atimes) bumps
// the ctime; neither makes a version (DESIGN §8), and the stored ctime
// follows so that rescans see the file as unchanged.
func TestAtimeOnlyChangeMakesNoVersion(t *testing.T) {
	e := newEnv(t)
	e.write("f", "data")
	e.rescan("")
	before := e.live("f").versions

	ts := []unix.Timespec{{Sec: 1_000_000_000}, {Nsec: unix.UTIME_OMIT}}
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, e.p("f"), ts, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		t.Fatal(err)
	}
	e.run(e.job(model.JobAttrib, "f"))
	if after := e.live("f"); after.versions != before {
		t.Fatalf("atime-only change created a version (%d -> %d, mask %d)", before, after.versions, after.mask)
	}
	var st unix.Stat_t
	if err := unix.Lstat(e.p("f"), &st); err != nil {
		t.Fatal(err)
	}
	var ctime, atime int64
	e.st.DB.QueryRow(`SELECT ctime_ns, atime_ns FROM current WHERE path = ?`, e.p("f")).Scan(&ctime, &atime)
	if ctime != st.Ctim.Nano() || atime != st.Atim.Nano() {
		t.Errorf("stored ctime/atime %d/%d, file has %d/%d", ctime, atime, st.Ctim.Nano(), st.Atim.Nano())
	}
}
