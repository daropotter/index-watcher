package watch

import (
	"bytes"
	"encoding/binary"
	"fmt"
)

// fanotify ABI constants (include/uapi/linux/fanotify.h). They are defined
// here so that the parser is portable and unit-testable on any OS.
const (
	fanMetadataVersion = 3
	fanMetadataLen     = 24 // sizeof(struct fanotify_event_metadata)

	fanInfoFID        = 1
	fanInfoDFIDName   = 2
	fanInfoDFID       = 3
	fanInfoOldDFIDNam = 10
	fanInfoNewDFIDNam = 12

	fanInfoHeaderLen = 4   // {u8 info_type; u8 pad; u16 len}
	fanFsidLen       = 8   // __kernel_fsid_t
	fanHandleHdrLen  = 8   // struct file_handle {u32 handle_bytes; i32 handle_type}
	fanMaxHandle     = 128 // MAX_HANDLE_SZ
)

// fanFsid is a filesystem id as reported by statfs(2) and fanotify.
type fanFsid [2]int32

// fanRecord is one fid information record of an event.
type fanRecord struct {
	typ        uint8
	fsid       fanFsid
	handleType int32
	handle     []byte // f_handle bytes (copied)
	name       string // for the *_NAME record types
}

// fanEvent is one fanotify event with its information records.
type fanEvent struct {
	mask    uint64
	fd      int32
	pid     int32
	records []fanRecord
}

// record returns the first record of type typ.
func (e *fanEvent) record(typ uint8) *fanRecord {
	for i := range e.records {
		if e.records[i].typ == typ {
			return &e.records[i]
		}
	}
	return nil
}

// parseFanotify parses a buffer filled by read(2) on a fanotify group fd.
// Records of unknown types are skipped. A malformed buffer yields the
// events parsed so far and an error.
func parseFanotify(buf []byte) ([]fanEvent, error) {
	ne := binary.NativeEndian
	var evs []fanEvent
	for len(buf) > 0 {
		if len(buf) < fanMetadataLen {
			return evs, fmt.Errorf("fanotify: short event header (%d bytes)", len(buf))
		}
		evLen := int(ne.Uint32(buf[0:]))
		vers := buf[4]
		metaLen := int(ne.Uint16(buf[6:]))
		if vers != fanMetadataVersion {
			return evs, fmt.Errorf("fanotify: unsupported metadata version %d", vers)
		}
		if evLen < fanMetadataLen || metaLen < fanMetadataLen || metaLen > evLen || evLen > len(buf) {
			return evs, fmt.Errorf("fanotify: bad event length %d (metadata %d, buffer %d)", evLen, metaLen, len(buf))
		}
		ev := fanEvent{
			mask: ne.Uint64(buf[8:]),
			fd:   int32(ne.Uint32(buf[16:])),
			pid:  int32(ne.Uint32(buf[20:])),
		}
		info := buf[metaLen:evLen]
		for len(info) > 0 {
			if len(info) < fanInfoHeaderLen {
				return evs, fmt.Errorf("fanotify: short info header")
			}
			typ := info[0]
			recLen := int(ne.Uint16(info[2:]))
			if recLen < fanInfoHeaderLen || recLen > len(info) {
				return evs, fmt.Errorf("fanotify: bad info record length %d", recLen)
			}
			rec := info[:recLen]
			info = info[recLen:]
			switch typ {
			case fanInfoFID, fanInfoDFID, fanInfoDFIDName, fanInfoOldDFIDNam, fanInfoNewDFIDNam:
			default:
				continue
			}
			r, err := parseFidRecord(typ, rec)
			if err != nil {
				return evs, err
			}
			ev.records = append(ev.records, r)
		}
		evs = append(evs, ev)
		buf = buf[evLen:]
	}
	return evs, nil
}

func parseFidRecord(typ uint8, rec []byte) (fanRecord, error) {
	ne := binary.NativeEndian
	const fixed = fanInfoHeaderLen + fanFsidLen + fanHandleHdrLen
	if len(rec) < fixed {
		return fanRecord{}, fmt.Errorf("fanotify: short fid record (%d bytes)", len(rec))
	}
	r := fanRecord{typ: typ}
	r.fsid[0] = int32(ne.Uint32(rec[4:]))
	r.fsid[1] = int32(ne.Uint32(rec[8:]))
	hb := int(ne.Uint32(rec[12:]))
	r.handleType = int32(ne.Uint32(rec[16:]))
	if hb > fanMaxHandle || fixed+hb > len(rec) {
		return fanRecord{}, fmt.Errorf("fanotify: bad file handle size %d", hb)
	}
	r.handle = bytes.Clone(rec[fixed : fixed+hb])
	if typ == fanInfoDFIDName || typ == fanInfoOldDFIDNam || typ == fanInfoNewDFIDNam {
		name := rec[fixed+hb:]
		i := bytes.IndexByte(name, 0)
		if i < 0 {
			return fanRecord{}, fmt.Errorf("fanotify: unterminated name")
		}
		r.name = string(name[:i])
	}
	return r, nil
}

// handleKey identifies a directory handle for per-batch caching.
func (r *fanRecord) handleKey() string {
	var b [12]byte
	ne := binary.NativeEndian
	ne.PutUint32(b[0:], uint32(r.fsid[0]))
	ne.PutUint32(b[4:], uint32(r.fsid[1]))
	ne.PutUint32(b[8:], uint32(r.handleType))
	return string(b[:]) + string(r.handle)
}
