// Package schema is the single source kfsgen generates from. A type marked
// kfs:record crosses between the Go core and the FSKit module, each field with
// its FSItemAttribute bit; a kfs:mask=<record> const block names sets.
package schema

//go:generate go run ../cmd/kfsgen -schema . -out ../wire -html ../docs/index.html -c ../fskit/gen/kfs_wire.h

// ItemID identifies an item: FSItemID (FSItem.h), the inode number.
type ItemID uint64

// ItemType is FSItemType: 1 file, 2 directory, 3 symlink, 4 FIFO,
// 5 character device, 6 block device, 7 socket.
type ItemType uint8

// Time is nanoseconds since 1970-01-01 UTC, the way APFS stores times.
type Time int64

// AttrMask selects fields of Attr: bit i is FSItemAttribute bit i. kfsgen
// generates it with one constant per field and the named sets.
type AttrMask uint64

// Attr is FSItemAttributes (FSItem.h): what getAttributes returns for an
// item, and what enumerateDirectory packs with each entry.
//
// kfs:record
type Attr struct {
	Type                     ItemType `kfs:"bit=0"`
	Mode                     uint32   `kfs:"bit=1"`
	LinkCount                uint32   `kfs:"bit=2"`
	UID                      uint32   `kfs:"bit=3"`
	GID                      uint32   `kfs:"bit=4"`
	Flags                    uint32   `kfs:"bit=5"`
	Size                     uint64   `kfs:"bit=6"`
	AllocSize                uint64   `kfs:"bit=7"`
	FileID                   ItemID   `kfs:"bit=8"`
	ParentID                 ItemID   `kfs:"bit=9"`
	AccessTime               Time     `kfs:"bit=10"`
	ModifyTime               Time     `kfs:"bit=11"`
	ChangeTime               Time     `kfs:"bit=12"`
	BirthTime                Time     `kfs:"bit=13"`
	BackupTime               Time     `kfs:"bit=14"`
	AddedTime                Time     `kfs:"bit=15"`
	SupportsLimitedXAttrs    bool     `kfs:"bit=16"`
	InhibitKernelOffloadedIO bool     `kfs:"bit=17"`
}

// The attribute set getAttributes asks for on macOS 26.6, for
// stat, open and getattrlist alike, without the undocumented bit 62 it also
// sets. It travels alone, one record per reply.
//
// kfs:mask=Attr
const AttrGetattr = 0x3fe7 // getAttributes: stat, open, getattrlist

// The attribute sets enumerateDirectory asks for on macOS 26.6.
// They travel in pages, one record per directory entry, so a record can be
// written as its difference to the previous one.
//
// kfs:mask=Attr,page
const (
	AttrFts    = 0x2d7b // fts: ls -l, du, find
	AttrFinder = 0x0941 // Finder's listing: name, type, modification time, size
	AttrLs     = 0x0101 // ls: type and file ID
)
