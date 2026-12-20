package indexer

import (
	"io"

	"github.com/daropotter/index-watcher/internal/fsmeta"
	"github.com/daropotter/index-watcher/internal/model"
)

// content fills the content-derived fields of m (hash, thumbnail) given the
// previous state prev of the same entry (nil for a new entry), following
// DESIGN §7.2 step 4:
//
//   - content is examined only when it may have changed (no previous
//     version, or size/mtime/ctime/inode differ, or the previous version
//     lacks the data) and, for live jobs, no later job for the same path is
//     pending (look-ahead coalescing: that job will do it);
//   - otherwise the previous values are carried over;
//   - the file is opened safely and must be the file m describes; after
//     reading it is stat'ed again, and if it changed meanwhile the result is
//     discarded (a later job fills it in), see readContent.
//
// Expensive work (big files, thumbnails) is done after committing what the
// batch has pending, so no transaction stays open meanwhile. content must
// be called before the job's own writes.
func (x *jobCtx) content(m, prev *model.FileMeta) error {
	m.HashAlgo, m.Hash, m.ThumbID = "", "", nil
	if m.Kind != model.KindFile {
		return nil
	}
	snap := x.snap
	wantHash := snap.hasher != nil && (snap.hashMax <= 0 || m.Size <= snap.hashMax)
	wantThumb := snap.thumbs != nil && snap.thumbs.Supports(m.Path, m.Size)
	if !wantHash && !wantThumb {
		return nil
	}
	changed := prev == nil || prev.Kind != model.KindFile || prev.Size != m.Size ||
		prev.MtimeNs != m.MtimeNs || prev.CtimeNs != m.CtimeNs || prev.Inode != m.Inode || prev.Dev != m.Dev
	needHash := wantHash && (changed || prev.Hash == "" || prev.HashAlgo != snap.hasher.Algo())
	needThumb := wantThumb && (changed || needHash)
	if !changed {
		if wantHash && !needHash {
			m.HashAlgo, m.Hash = prev.HashAlgo, prev.Hash
		}
		if wantThumb && !needThumb {
			m.ThumbID = prev.ThumbID
		}
	}
	if !needHash && !needThumb {
		return nil
	}
	if x.live && x.ix.q.PendingFor(m.Path) {
		// A later job for this path will compute it; until then unknown.
		if !changed {
			m.ThumbID = prev.ThumbID
		}
		return nil
	}
	if (needThumb || m.Size > inlineContentMax) && x.b.hasPending() {
		if err := x.b.flush(); err != nil {
			return err
		}
	}

	t := x.snap.treeFor(m.Path)
	if t == nil {
		return nil
	}
	hash, th, err := x.readContent(t.root, m, needHash, needThumb)
	if err != nil || (hash == "" && th == nil) {
		return err
	}
	if hash != "" {
		m.HashAlgo, m.Hash = snap.hasher.Algo(), hash
	}
	if th != nil {
		if err := x.b.ensureTx(); err != nil {
			return err
		}
		id, err := x.tx().PutThumbnail(th)
		if err != nil {
			return err
		}
		m.ThumbID = &id
	}
	return nil
}

// readContent hashes and/or thumbnails the file described by m. The file is
// opened without following symlinks in any component below the tree root,
// and the opened file must be the one m describes (same device, inode, size,
// mtime and ctime): a directory swapped for a symlink, or a file replaced,
// between the lstat and the open must never attach another file's content
// to m (the indexer can read files the owner of m cannot). The file is
// stat'ed again after reading; if it changed meanwhile, the results are
// discarded (a later job fills them in). Failures other than transient ones
// and cancellation leave the content unknown.
func (x *jobCtx) readContent(root string, m *model.FileMeta, needHash, needThumb bool) (string, *model.Thumbnail, error) {
	snap := x.snap
	f, err := fsmeta.OpenBeneath(root, m.Path)
	if err != nil {
		if isTransient(err) {
			return "", nil, err
		}
		x.ix.log.Debug("cannot open file to read its content", "path", m.Path, "err", err)
		return "", nil, nil
	}
	defer f.Close()
	if fm, err := x.ix.opt.Fstat(f); err != nil || !sameContentState(m, fm) {
		x.ix.log.Debug("file opened is not the one examined, content left unknown", "path", m.Path, "err", err)
		return "", nil, nil
	}

	var hash string
	if needHash {
		h, err := snap.hasher.Hash(x.ctx, f)
		if err != nil {
			if x.ctx.Err() != nil {
				return "", nil, x.ctx.Err()
			}
			if isTransient(err) {
				return "", nil, err
			}
			x.ix.log.Debug("hashing failed", "path", m.Path, "err", err)
		} else {
			hash = h
		}
	}
	var th *model.Thumbnail
	if needThumb {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			x.ix.log.Debug("thumbnail failed", "path", m.Path, "err", err)
		} else if t, err := snap.thumbs.MakeFromReader(x.ctx, f); err != nil {
			if x.ctx.Err() != nil {
				return "", nil, x.ctx.Err()
			}
			x.ix.log.Debug("thumbnail failed", "path", m.Path, "err", err)
		} else {
			th = t
		}
	}
	if hash == "" && th == nil {
		return "", nil, nil
	}
	// Discard results if the file changed while it was read.
	if fm, err := x.ix.opt.Fstat(f); err != nil || !sameContentState(m, fm) {
		x.ix.log.Debug("file changed while reading it, content left unknown", "path", m.Path)
		return "", nil, nil
	}
	return hash, th, nil
}

// sameContentState reports whether cur is the file m describes, unchanged
// as far as its content is concerned.
func sameContentState(m, cur *model.FileMeta) bool {
	return sameIdentity(m, cur) && cur.Size == m.Size && cur.MtimeNs == m.MtimeNs && cur.CtimeNs == m.CtimeNs
}
