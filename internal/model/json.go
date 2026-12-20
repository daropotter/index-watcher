package model

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"unicode/utf8"
)

// Linux paths are byte strings, not text: a file name may be any byte
// sequence without '/' and NUL, and names that are not valid UTF-8 (Latin-1
// names from old systems, SMB/NFS shares, archives) are common.
// encoding/json replaces invalid UTF-8 with U+FFFD, so a path written as a
// plain JSON string would name a different file after the round trip.
//
// Job and MountIdentity therefore encode every path-like field that is not
// valid UTF-8 as base64 of its raw bytes in a sibling field with the suffix
// "_b64" (e.g. "path_b64") instead of the plain field. Valid UTF-8 (the
// normal case) keeps the plain field, so job files stay readable and files
// written by older versions decode unchanged (DESIGN §5.2).

// rawString is the byte-exact JSON form of one string field: plain when it
// is valid UTF-8, otherwise base64 in the companion field.
func rawString(s string) (plain, b64 string) {
	if utf8.ValidString(s) {
		return s, ""
	}
	return "", base64.StdEncoding.EncodeToString([]byte(s))
}

// fromRaw is the inverse of rawString: the base64 form wins when present.
func fromRaw(field, plain, b64 string) (string, error) {
	if b64 == "" {
		return plain, nil
	}
	b, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", fmt.Errorf("model: invalid %s_b64: %w", field, err)
	}
	return string(b), nil
}

// jobFields is Job without its methods (avoids recursion in the JSON
// methods); the JSON tags are Job's.
type jobFields Job

type jobWire struct {
	jobFields
	TreeB64    string `json:"tree_b64,omitempty"`
	PathB64    string `json:"path_b64,omitempty"`
	OldPathB64 string `json:"old_path_b64,omitempty"`
}

// MarshalJSON encodes the job losslessly (see rawString).
func (j Job) MarshalJSON() ([]byte, error) {
	w := jobWire{jobFields: jobFields(j)}
	w.Tree, w.TreeB64 = rawString(j.Tree)
	w.Path, w.PathB64 = rawString(j.Path)
	w.OldPath, w.OldPathB64 = rawString(j.OldPath)
	return json.Marshal(w)
}

// UnmarshalJSON decodes plain and base64 path fields.
func (j *Job) UnmarshalJSON(data []byte) error {
	var w jobWire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	var err error
	if w.Tree, err = fromRaw("tree", w.Tree, w.TreeB64); err != nil {
		return err
	}
	if w.Path, err = fromRaw("path", w.Path, w.PathB64); err != nil {
		return err
	}
	if w.OldPath, err = fromRaw("old_path", w.OldPath, w.OldPathB64); err != nil {
		return err
	}
	*j = Job(w.jobFields)
	return nil
}

type identityFields MountIdentity

type identityWire struct {
	identityFields
	MountPointB64 string `json:"mount_point_b64,omitempty"`
	SourceB64     string `json:"source_b64,omitempty"`
	RootB64       string `json:"root_b64,omitempty"`
}

// MarshalJSON encodes the identity losslessly: mount points and sources
// (e.g. share names) are byte strings too, and a mangled identity would
// never match the mount table again, keeping the tree offline for good.
func (m MountIdentity) MarshalJSON() ([]byte, error) {
	w := identityWire{identityFields: identityFields(m)}
	w.MountPoint, w.MountPointB64 = rawString(m.MountPoint)
	w.Source, w.SourceB64 = rawString(m.Source)
	w.Root, w.RootB64 = rawString(m.Root)
	return json.Marshal(w)
}

// UnmarshalJSON decodes plain and base64 fields.
func (m *MountIdentity) UnmarshalJSON(data []byte) error {
	var w identityWire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	var err error
	if w.MountPoint, err = fromRaw("mount_point", w.MountPoint, w.MountPointB64); err != nil {
		return err
	}
	if w.Source, err = fromRaw("source", w.Source, w.SourceB64); err != nil {
		return err
	}
	if w.Root, err = fromRaw("root", w.Root, w.RootB64); err != nil {
		return err
	}
	*m = MountIdentity(w.identityFields)
	return nil
}
