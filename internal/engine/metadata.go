package engine

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"

	"golang.org/x/sys/unix"
)

// MetadataSupport records whether an optional metadata class (extended
// attributes or ACLs) was captured from the filesystem or unavailable there.
type MetadataSupport string

// Metadata capture states stored in ManifestEntry.
const (
	// MetadataCaptured means the filesystem supports this metadata class and
	// the manifest holds the complete value (possibly empty when none was set).
	MetadataCaptured MetadataSupport = "captured"
	// MetadataUnsupported means the filesystem does not support this metadata
	// class (ENOTSUP / EOPNOTSUPP / ENOSYS), so nothing was captured.
	MetadataUnsupported MetadataSupport = "unsupported"
)

// ACLKind identifies the OS-native ACL encoding carried in FileACL.
type ACLKind string

// Supported ACL encodings.
const (
	ACLKindDarwinFilesec ACLKind = "darwin-filesec"
	ACLKindLinuxPOSIX    ACLKind = "linux-posix"
)

// XattrEntry is one extended attribute name and raw value. Name is stored as
// raw bytes (base64 in JSON) so non-UTF-8 attribute names round-trip without
// UTF-8 replacement corruption.
type XattrEntry struct {
	Name  []byte `json:"name"`
	Value []byte `json:"value"`
}

// FileACL holds an OS-native ACL blob captured from a file.
type FileACL struct {
	Kind    ACLKind `json:"kind"`
	Access  []byte  `json:"access,omitempty"`
	Default []byte  `json:"default,omitempty"`
}

// FileMetadata holds the extended attributes and ACL of a file.
type FileMetadata struct {
	XattrsStatus  MetadataSupport
	Xattrs        []XattrEntry
	DroppedXattrs []string
	ACLStatus     MetadataSupport
	ACL           *FileACL
}

// LostByReplacing names what f has and a new file in its place would not have:
// its extended attributes and its access list. What the system attaches by
// itself is not named, except the access rights of single programs on a Mac. A
// file with a protection of the system is ErrProtectedMetadata.
func LostByReplacing(f *os.File) ([]string, error) {
	m, err := readFileMetadata(f)
	if err != nil {
		return nil, err
	}
	names := slices.Clone(m.DroppedXattrs)
	for _, x := range m.Xattrs {
		names = append(names, string(x.Name))
	}
	if m.ACL != nil && len(m.ACL.Access)+len(m.ACL.Default) > 0 {
		names = append(names, "an access list (ACL)")
	}
	return names, nil
}

// metadataOps abstracts reading and applying extended file metadata so
// platform differences sit behind an interface and tests can simulate
// filesystems without xattr or ACL support.
type metadataOps interface {
	Read(f *os.File) (FileMetadata, error)
	Apply(f *os.File, m FileMetadata) error
}

type osMetadataOps struct{}

func (osMetadataOps) Read(f *os.File) (FileMetadata, error) {
	return readFileMetadata(f)
}

func (osMetadataOps) Apply(f *os.File, m FileMetadata) error {
	return applyFileMetadata(f, m)
}

const maxXattrRetries = 8

func isUnsupportedMetadataErr(err error) bool {
	return errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS)
}

// readAllXattrs reads every extended attribute on f, passing each name to
// classify first (which may skip an OS-attached attribute or refuse a
// protected target), sorted by raw byte order.
func readAllXattrs(f *os.File, classify func([]byte) (skip bool, err error)) (MetadataSupport, []XattrEntry, error) {
	names, supported, err := listXattrNames(f)
	if err != nil {
		return "", nil, err
	}
	if !supported {
		return MetadataUnsupported, nil, nil
	}
	slices.SortFunc(names, bytes.Compare)
	var entries []XattrEntry
	for _, name := range names {
		if classify != nil {
			skip, cerr := classify(name)
			if cerr != nil {
				return "", nil, cerr
			}
			if skip {
				continue
			}
		}
		val, err := readOneXattr(f, name)
		if isMissingXattrErr(err) {
			continue
		}
		if err != nil {
			return "", nil, err
		}
		entries = append(entries, XattrEntry{Name: bytes.Clone(name), Value: val})
	}
	return MetadataCaptured, entries, nil
}

func listXattrNames(f *os.File) ([][]byte, bool, error) {
	fd := int(f.Fd())
	for range maxXattrRetries {
		n, err := unix.Flistxattr(fd, nil)
		if isUnsupportedMetadataErr(err) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("list extended attributes of %q: %w", f.Name(), err)
		}
		if n == 0 {
			return nil, true, nil
		}
		buf := make([]byte, n)
		n, err = unix.Flistxattr(fd, buf)
		if errors.Is(err, unix.ERANGE) {
			continue
		}
		if isUnsupportedMetadataErr(err) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("list extended attributes of %q: %w", f.Name(), err)
		}
		var names [][]byte
		for _, name := range bytes.Split(buf[:n], []byte{0}) {
			if len(name) > 0 {
				names = append(names, bytes.Clone(name))
			}
		}
		return names, true, nil
	}
	return nil, false, fmt.Errorf("list extended attributes of %q: size kept changing", f.Name())
}

func readOneXattr(f *os.File, name []byte) ([]byte, error) {
	fd := int(f.Fd())
	nameStr := string(name)
	for range maxXattrRetries {
		n, err := unix.Fgetxattr(fd, nameStr, nil)
		if err != nil {
			return nil, fmt.Errorf("read extended attribute %q of %q: %w", nameStr, f.Name(), err)
		}
		if n == 0 {
			return []byte{}, nil
		}
		buf := make([]byte, n)
		n, err = unix.Fgetxattr(fd, nameStr, buf)
		if errors.Is(err, unix.ERANGE) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read extended attribute %q of %q: %w", nameStr, f.Name(), err)
		}
		return buf[:n], nil
	}
	return nil, fmt.Errorf("read extended attribute %q of %q: size kept changing", nameStr, f.Name())
}

func setOneXattr(f *os.File, name, val []byte) error {
	if val == nil {
		val = []byte{}
	}
	if err := unix.Fsetxattr(int(f.Fd()), string(name), val, 0); err != nil {
		return fmt.Errorf("set extended attribute %q on %q: %w", string(name), f.Name(), err)
	}
	return nil
}

func sortXattrs(in []XattrEntry) []XattrEntry {
	if len(in) == 0 {
		return nil
	}
	out := make([]XattrEntry, len(in))
	copy(out, in)
	slices.SortFunc(out, func(a, b XattrEntry) int {
		return bytes.Compare(a.Name, b.Name)
	})
	return out
}

func equalXattrs(a, b []XattrEntry) bool {
	sa, sb := sortXattrs(a), sortXattrs(b)
	if len(sa) != len(sb) {
		return false
	}
	for i := range sa {
		if !bytes.Equal(sa[i].Name, sb[i].Name) || !bytes.Equal(sa[i].Value, sb[i].Value) {
			return false
		}
	}
	return true
}

// ReadFileMetadata captures the extended attributes and ACL of an open file.
func ReadFileMetadata(f *os.File) (FileMetadata, error) {
	return readFileMetadata(f)
}

// ClearFileACL removes the ACL that a new file got from its folder.
func ClearFileACL(f *os.File) error {
	m, err := readFileMetadata(f)
	if err != nil || m.ACL == nil {
		return err
	}
	return applyFileMetadata(f, FileMetadata{ACLStatus: MetadataCaptured})
}

// CreateFoldersNoFollow creates the missing folders of the absolute path dir
// with owner-only rights. A link on the way is ErrPathLink and is not followed.
func CreateFoldersNoFollow(dir string) error {
	return (&Engine{}).createTargetParents(dir)
}

// EqualFileMetadata reports whether a and b hold the same captured extended
// attributes, dropped OS attribute names, and ACL state.
func EqualFileMetadata(a, b FileMetadata) bool {
	if a.XattrsStatus != b.XattrsStatus || a.ACLStatus != b.ACLStatus {
		return false
	}
	if !equalXattrs(a.Xattrs, b.Xattrs) || !equalACL(a.ACL, b.ACL) {
		return false
	}
	if len(a.DroppedXattrs) != len(b.DroppedXattrs) {
		return false
	}
	da := slices.Clone(a.DroppedXattrs)
	db := slices.Clone(b.DroppedXattrs)
	slices.Sort(da)
	slices.Sort(db)
	return slices.Equal(da, db)
}

func equalACL(a, b *FileACL) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Kind == b.Kind && bytes.Equal(a.Access, b.Access) && bytes.Equal(a.Default, b.Default)
}
