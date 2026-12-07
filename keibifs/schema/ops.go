package schema

// Operations: one struct per FSKit callback, marked kfs:op=<code> with the
// fskit= callback and the cgofuse= methods. Fields tagged in travel to Go,
// fields tagged out come back with an errno; a []byte field is a span.

// Name is a file name: FSFileName's bytes, at most 255 (NAME_MAX).
type Name []byte

// Bytes is file data, a link target or an extended attribute's value.
type Bytes []byte

// Page is a directory page: entries, each an Entry header, its attribute
// layout for the requested set (if any), and its name, padded to 8 bytes.
type Page []byte

// Errno is a POSIX error number, 0 for success.
type Errno int32

// OpenModes are FSVolumeOpenModes: FREAD 1, FWRITE 2.
type OpenModes uint32

// AccessMask is FSAccessMask (FSVolume.h:888): read 2, write 4, execute 8,
// delete 16, and more.
type AccessMask uint32

// XattrPolicy is FSSetXattrPolicy: always set 0, must create 1, must replace
// 2, delete 3.
type XattrPolicy uint8

// Statfs is FSStatFSResult (FSVolume.h:326), what volumeStatistics returns.
//
// kfs:record=fixed
type Statfs struct {
	BlockSize       uint64 `kfs:"bit=0"`
	IOSize          uint64 `kfs:"bit=1"`
	TotalBlocks     uint64 `kfs:"bit=2"`
	AvailableBlocks uint64 `kfs:"bit=3"`
	FreeBlocks      uint64 `kfs:"bit=4"`
	TotalFiles      uint64 `kfs:"bit=5"`
	FreeFiles       uint64 `kfs:"bit=6"`
	NameMax         uint64 `kfs:"bit=7"`
}

// Activate builds the volume and returns its root (FSVolume.h:675).
//
// kfs:op=1 fskit=activateWithOptions:replyHandler: cgofuse=Init,Getattr
type Activate struct {
	Root ItemID `kfs:"out"`
	Attr Attr   `kfs:"out"`
}

// Deactivate tears the volume down after unmount (FSVolume.h:694).
//
// kfs:op=2 fskit=deactivateWithOptions:replyHandler: cgofuse=Destroy
type Deactivate struct{}

// Statistics refreshes the module's copy of the volume statistics, which
// FSKit reads synchronously (FSVolume.h:384).
//
// kfs:op=3 fskit=volumeStatistics cgofuse=Statfs
type Statistics struct {
	Stat Statfs `kfs:"out"`
}

// GetAttr returns the attributes FSKit asks for (FSVolume.h:444).
//
// kfs:op=4 fskit=getAttributes:ofItem:replyHandler: cgofuse=Getattr
type GetAttr struct {
	Item   ItemID   `kfs:"in"`
	Wanted AttrMask `kfs:"in"`
	Attr   Attr     `kfs:"out"`
}

// SetAttr applies the attributes set in the request, one cgofuse call per
// attribute, and returns the item's attributes after (FSVolume.h:470).
//
// kfs:op=5 fskit=setAttributes:onItem:replyHandler: cgofuse=Chmod,Chown,Truncate,Utimens,Chflags,Setcrtime,Setchgtime,Getattr
type SetAttr struct {
	Item ItemID `kfs:"in"`
	Set  Attr   `kfs:"in"`
	Attr Attr   `kfs:"out"`
}

// Lookup finds a name in a directory (FSVolume.h:486). Go returns the
// item's attributes too, so the getattr that follows can be answered in the
// module.
//
// kfs:op=6 fskit=lookupItemNamed:inDirectory:replyHandler: cgofuse=Getattr
type Lookup struct {
	Dir  ItemID   `kfs:"in"`
	Name Name     `kfs:"in"`
	Item ItemID   `kfs:"out"`
	Type ItemType `kfs:"out"`
	Attr Attr     `kfs:"out"`
}

// Reclaim says the kernel dropped its last reference (FSVolume.h:502).
//
// kfs:op=7 fskit=reclaimItem:replyHandler:
type Reclaim struct {
	Item ItemID `kfs:"in"`
}

// ReadLink returns a symbolic link's target (FSVolume.h:511).
//
// kfs:op=8 fskit=readSymbolicLink:replyHandler: cgofuse=Readlink
type ReadLink struct {
	Item   ItemID `kfs:"in"`
	Target Bytes  `kfs:"out"`
}

// Create makes a file or a directory (FSVolume.h:525).
//
// kfs:op=9 fskit=createItemNamed:type:inDirectory:attributes:replyHandler: cgofuse=Create,Mknod,Open,Release,Mkdir,Getattr
type Create struct {
	Dir  ItemID   `kfs:"in"`
	Name Name     `kfs:"in"`
	Type ItemType `kfs:"in"`
	Set  Attr     `kfs:"in"`
	Item ItemID   `kfs:"out"`
	Attr Attr     `kfs:"out"`
}

// Symlink makes a symbolic link (FSVolume.h:544).
//
// kfs:op=10 fskit=createSymbolicLinkNamed:inDirectory:attributes:linkContents:replyHandler: cgofuse=Symlink,Getattr
type Symlink struct {
	Dir    ItemID `kfs:"in"`
	Name   Name   `kfs:"in"`
	Target Bytes  `kfs:"in"`
	Set    Attr   `kfs:"in"`
	Item   ItemID `kfs:"out"`
	Attr   Attr   `kfs:"out"`
}

// Link makes a hard link (FSVolume.h:566).
//
// kfs:op=11 fskit=createLinkToItem:named:inDirectory:replyHandler: cgofuse=Link
type Link struct {
	Item ItemID `kfs:"in"`
	Dir  ItemID `kfs:"in"`
	Name Name   `kfs:"in"`
}

// Remove removes a name (FSVolume.h:582); the item goes on reclaim.
//
// kfs:op=12 fskit=removeItem:named:fromDirectory:replyHandler: cgofuse=Unlink,Rmdir
type Remove struct {
	Item ItemID `kfs:"in"`
	Dir  ItemID `kfs:"in"`
	Name Name   `kfs:"in"`
}

// Rename moves a name, replacing an existing target (FSVolume.h:624).
//
// kfs:op=13 fskit=renameItem:inDirectory:named:toNewName:inDirectory:overItem:replyHandler: cgofuse=Rename
type Rename struct {
	Item    ItemID `kfs:"in"`
	FromDir ItemID `kfs:"in"`
	From    Name   `kfs:"in"`
	ToDir   ItemID `kfs:"in"`
	To      Name   `kfs:"in"`
	Over    ItemID `kfs:"in"`
}

// Enumerate returns a page of a directory from a cookie, with the requested
// attributes of each entry (FSVolume.h:655).
//
// kfs:op=14 fskit=enumerateDirectory:startingAtCookie:verifier:providingAttributes:usingPacker:replyHandler: cgofuse=Opendir,Readdir,Releasedir
type Enumerate struct {
	Dir         ItemID   `kfs:"in"`
	Cookie      uint64   `kfs:"in"`
	Verifier    uint64   `kfs:"in"`
	Wanted      AttrMask `kfs:"in"`
	NewVerifier uint64   `kfs:"out"`
	Entries     uint32   `kfs:"out"`
	Page        Page     `kfs:"out"`
}

// Entry heads one directory entry inside a Page.
//
// kfs:record=fixed
type Entry struct {
	Item       ItemID   `kfs:"bit=0"`
	NextCookie uint64   `kfs:"bit=1"`
	Size       uint32   `kfs:"bit=2"`
	NameLen    uint16   `kfs:"bit=3"`
	Type       ItemType `kfs:"bit=4"`
}

// Open records read or write access to an item (FSVolume.h:819).
//
// kfs:op=15 fskit=openItem:withModes:replyHandler: cgofuse=Open,Opendir
type Open struct {
	Item  ItemID    `kfs:"in"`
	Modes OpenModes `kfs:"in"`
	// Grant is the FSKernelCacheCoherencyType the module grants the kernel for
	// the item on macOS 27 (0 NoCache, 1 ReadCache); older macOS ignores it.
	Grant uint32 `kfs:"out"`
}

// Close drops modes the item no longer needs (FSVolume.h:830).
//
// kfs:op=16 fskit=closeItem:keepingModes:replyHandler: cgofuse=Flush,Release,Releasedir
type Close struct {
	Item ItemID    `kfs:"in"`
	Keep OpenModes `kfs:"in"`
}

// Read reads file bytes into the reply's span (FSVolume.h:858).
//
// kfs:op=17 fskit=readFromFile:offset:length:intoBuffer:replyHandler: cgofuse=Read
type Read struct {
	Item   ItemID `kfs:"in"`
	Offset int64  `kfs:"in"`
	Length uint64 `kfs:"in"`
	Data   Bytes  `kfs:"out"`
}

// Write writes the request's span (FSVolume.h:877).
//
// kfs:op=18 fskit=writeContents:toFile:atOffset:replyHandler: cgofuse=Write
type Write struct {
	Item    ItemID `kfs:"in"`
	Offset  int64  `kfs:"in"`
	Data    Bytes  `kfs:"in"`
	Written uint64 `kfs:"out"`
}

// GetXattr reads an extended attribute (FSVolume.h:745).
//
// kfs:op=19 fskit=getXattrNamed:ofItem:replyHandler: cgofuse=Getxattr
type GetXattr struct {
	Item  ItemID `kfs:"in"`
	Name  Name   `kfs:"in"`
	Value Bytes  `kfs:"out"`
}

// SetXattr sets or removes an extended attribute (FSVolume.h:760).
//
// kfs:op=20 fskit=setXattrNamed:toData:onItem:policy:replyHandler: cgofuse=Setxattr,Removexattr
type SetXattr struct {
	Item   ItemID      `kfs:"in"`
	Name   Name        `kfs:"in"`
	Value  Bytes       `kfs:"in"`
	Policy XattrPolicy `kfs:"in"`
}

// ListXattrs lists extended attribute names, each ending in a 0 byte
// (FSVolume.h:773).
//
// kfs:op=21 fskit=listXattrsOfItem:replyHandler: cgofuse=Listxattr
type ListXattrs struct {
	Item  ItemID `kfs:"in"`
	Names Bytes  `kfs:"out"`
}

// Access checks permission for the requested access (FSVolume.h:945).
//
// kfs:op=22 fskit=checkAccessToItem:requestedAccess:replyHandler: cgofuse=Access
type Access struct {
	Item    ItemID     `kfs:"in"`
	Mask    AccessMask `kfs:"in"`
	Allowed bool       `kfs:"out"`
}

// WaitInvalidate is the module's long poll for cache invalidations: Go answers
// with an item and Action (coherency action, type, cache mode in bytes 0-2),
// the next request brings the errno in DoneErr, and ECANCELED ends the poll.
//
// kfs:op=23 fskit=setCacheStateForItem:cacheMode:coherencyType:coherencyAction: cgofuse=Notify
type WaitInvalidate struct {
	DoneErr Errno  `kfs:"in"`
	Item    ItemID `kfs:"out"`
	Action  uint32 `kfs:"out"`
}
