// KFSBridge is the FSKit volume of keibifs: every callback becomes a request in
// a slot of the shared memory a Go process made (fskit/kfs_shm.h). The mount
// source <id>+bridge maps the App Group region 74WXJSBRUQ.keibifs/<id>.

#import <Foundation/Foundation.h>
#import <FSKit/FSKit.h>
#import <os/lock.h>

#include "kfs_shm.h"

static const uint64_t kSpinNs = 20000; // spin before parking for a reply

static inline NSError *bposix(int e) { return fs_errorForPOSIXError(e); }

@interface KFSBridgeItem : FSItem
@property (nonatomic, readonly) uint64_t itemID;
@property (nonatomic) uint32_t grant; // the coherency type granted at the last open (macOS 27)
@end

@implementation KFSBridgeItem
- (instancetype)initWithID:(uint64_t)itemID {
    if ((self = [super init])) _itemID = itemID;
    return self;
}
@end

static inline uint64_t idOf(FSItem *item) { return ((KFSBridgeItem *)item).itemID; }

static inline struct timespec tsOf(int64_t ns) {
    int64_t s = ns / 1000000000, r = ns % 1000000000;
    if (r < 0) {
        s--;
        r += 1000000000;
    }
    return (struct timespec){s, r};
}

static inline int64_t nsOf(struct timespec t) { return (int64_t)t.tv_sec * 1000000000 + t.tv_nsec; }

// attrsOf builds FSKit's attribute object from a fixed-layout record, setting
// only the fields in m.
static FSItemAttributes *attrsOf(const kfs_attr *x, uint64_t m) {
    FSItemAttributes *a = [[FSItemAttributes alloc] init];
    if (m & KFS_ATTR_TYPE) a.type = x->type;
    if (m & KFS_ATTR_MODE) a.mode = x->mode;
    if (m & KFS_ATTR_LINK_COUNT) a.linkCount = x->link_count;
    if (m & KFS_ATTR_UID) a.uid = x->uid;
    if (m & KFS_ATTR_GID) a.gid = x->gid;
    if (m & KFS_ATTR_FLAGS) a.flags = x->flags;
    if (m & KFS_ATTR_SIZE) a.size = x->size;
    if (m & KFS_ATTR_ALLOC_SIZE) a.allocSize = x->alloc_size;
    if (m & KFS_ATTR_FILE_ID) a.fileID = x->file_id;
    if (m & KFS_ATTR_PARENT_ID) a.parentID = x->parent_id;
    if (m & KFS_ATTR_ACCESS_TIME) a.accessTime = tsOf(x->access_time);
    if (m & KFS_ATTR_MODIFY_TIME) a.modifyTime = tsOf(x->modify_time);
    if (m & KFS_ATTR_CHANGE_TIME) a.changeTime = tsOf(x->change_time);
    if (m & KFS_ATTR_BIRTH_TIME) a.birthTime = tsOf(x->birth_time);
    if (m & KFS_ATTR_BACKUP_TIME) a.backupTime = tsOf(x->backup_time);
    if (m & KFS_ATTR_ADDED_TIME) a.addedTime = tsOf(x->added_time);
    if (m & KFS_ATTR_SUPPORTS_LIMITED_X_ATTRS) a.supportsLimitedXAttrs = x->supports_limited_x_attrs;
    if (m & KFS_ATTR_INHIBIT_KERNEL_OFFLOADED_IO) a.inhibitKernelOffloadedIO = x->inhibit_kernel_offloaded_io;
    return a;
}

// setOf copies the attributes a set-attributes request carries into a record
// and returns the mask of those it holds.
static uint64_t setOf(FSItemSetAttributesRequest *r, kfs_attr *x) {
    uint64_t m = 0;
    memset(x, 0, sizeof *x);
    if (!r) return 0;
#define TAKE(bit, field, value)                                                                                         \
    if ([r isValid:(FSItemAttribute)bit]) {                                                                             \
        x->field = value;                                                                                               \
        m |= bit;                                                                                                       \
    }
    TAKE(KFS_ATTR_TYPE, type, (uint8_t)r.type)
    TAKE(KFS_ATTR_MODE, mode, r.mode)
    TAKE(KFS_ATTR_LINK_COUNT, link_count, r.linkCount)
    TAKE(KFS_ATTR_UID, uid, r.uid)
    TAKE(KFS_ATTR_GID, gid, r.gid)
    TAKE(KFS_ATTR_FLAGS, flags, r.flags)
    TAKE(KFS_ATTR_SIZE, size, r.size)
    TAKE(KFS_ATTR_ALLOC_SIZE, alloc_size, r.allocSize)
    TAKE(KFS_ATTR_ACCESS_TIME, access_time, nsOf(r.accessTime))
    TAKE(KFS_ATTR_MODIFY_TIME, modify_time, nsOf(r.modifyTime))
    TAKE(KFS_ATTR_CHANGE_TIME, change_time, nsOf(r.changeTime))
    TAKE(KFS_ATTR_BIRTH_TIME, birth_time, nsOf(r.birthTime))
    TAKE(KFS_ATTR_BACKUP_TIME, backup_time, nsOf(r.backupTime))
    TAKE(KFS_ATTR_ADDED_TIME, added_time, nsOf(r.addedTime))
#undef TAKE
    return m;
}

// putBytes copies n bytes into the slot's variable area at *used and returns
// the span that names them.
static inline kfs_span putBytes(kfs_slot *s, uint32_t *used, const void *p, size_t n) {
    kfs_span sp = {*used, (uint32_t)n};
    if (n) memcpy(s->var + *used, p, n);
    *used += (uint32_t)((n + 7) & ~(size_t)7);
    return sp;
}

static inline kfs_span putName(kfs_slot *s, uint32_t *used, FSFileName *name) {
    return putBytes(s, used, name.data.bytes, name.data.length);
}

static inline FSFileName *nameOf(kfs_slot *s, kfs_span sp) {
    return [FSFileName nameWithBytes:(const char *)s->var + sp.off length:sp.len];
}

@interface KFSBridgeVolume : FSVolume <FSVolumeOperations, FSVolumeOpenCloseOperations, FSVolumeReadWriteOperations,
                                       FSVolumeXattrOperations, FSVolumeAccessCheckOperations>
@end

@implementation KFSBridgeVolume {
    kfs_shm *_m;
    os_unfair_lock _lock;
    NSMutableDictionary<NSNumber *, KFSBridgeItem *> *_items; // live FSItems by item ID, until reclaim
    FSVolumeSupportedCapabilities *_caps;
    FSStatFSResult *_stats;
    dispatch_semaphore_t _pollDone; // signalled when pollInvalidations returns
    dispatch_queue_t _reads;        // concurrent: readFromFile answers here (F1)
    dispatch_group_t _readsInFlight; // reads not answered yet, for deactivate
    BOOL _polling;                  // pollInvalidations runs (macOS 27)
    BOOL _accessCheck;              // the mount source asks for a per-call access check (+access)
}

- (instancetype)initWithRegion:(kfs_shm *)m volumeID:(FSVolumeIdentifier *)vid name:(FSFileName *)name {
    if (!(self = [super initWithVolumeID:vid volumeName:name])) return nil;
    _m = m;
    _lock = OS_UNFAIR_LOCK_INIT;
    _items = [NSMutableDictionary dictionary];
    _pollDone = dispatch_semaphore_create(0);
    _reads = dispatch_queue_create("com.keibisoft.keibifs.reads",
                                   dispatch_queue_attr_make_with_qos_class(DISPATCH_QUEUE_CONCURRENT, QOS_CLASS_USER_INITIATED, 0));
    _readsInFlight = dispatch_group_create();
    _caps = [[FSVolumeSupportedCapabilities alloc] init];
    _caps.supportsPersistentObjectIDs = YES;
    _caps.supports64BitObjectIDs = YES;
    _caps.supportsSymbolicLinks = YES;
    _caps.supportsHardLinks = YES;
    _caps.supports2TBFiles = YES;
    _caps.supportsSparseFiles = YES;
    _caps.supportsHiddenFiles = YES;
    _caps.caseFormat = FSVolumeCaseFormatSensitive;
    _stats = [[FSStatFSResult alloc] initWithFileSystemTypeName:@"keibifs"];
    _stats.blockSize = 4096;
    _stats.ioSize = 1 << 20;
    return self;
}

// itemFor returns the one FSItem for an item ID, making it on first sight.
- (KFSBridgeItem *)itemFor:(uint64_t)itemID {
    os_unfair_lock_lock(&_lock);
    KFSBridgeItem *it = _items[@(itemID)];
    if (!it) {
        it = [[KFSBridgeItem alloc] initWithID:itemID];
        _items[@(itemID)] = it;
    }
    os_unfair_lock_unlock(&_lock);
    return it;
}

// existingItemFor returns the FSItem FSKit holds for an item ID, or nil; it
// never makes one.
- (KFSBridgeItem *)existingItemFor:(uint64_t)itemID {
    os_unfair_lock_lock(&_lock);
    KFSBridgeItem *it = _items[@(itemID)];
    os_unfair_lock_unlock(&_lock);
    return it;
}

// errnoOfError is the POSIX errno an FSKit call failed with, or EIO.
static int errnoOfError(NSError *e) {
    if (!e) return 0;
    if ([e.domain isEqualToString:NSPOSIXErrorDomain]) return (int)e.code;
    NSLog(@"keibifs: setCacheState failed: %@", e);
    return EIO;
}

// pollInvalidations keeps one WaitInvalidate request in flight and makes the
// setCacheStateForItem call each answer asks for, with no lock held, as the
// kernel can call back. It ends on ECANCELED or ENOSYS.
- (void)pollInvalidations API_AVAILABLE(macos(27.0)) {
    int32_t done = 0;
    for (;;) {
        int i = kfs_acquire(_m);
        kfs_slot *s = kfs_slot_at(_m, i);
        ((kfs_wait_invalidate_in *)s->req_area)->done_err = done;
        int err = kfs_call(_m, i, KFS_OP_WAIT_INVALIDATE, 0, kSpinNs);
        kfs_wait_invalidate_out o = {0};
        if (!err) o = *(const kfs_wait_invalidate_out *)s->resp_area;
        kfs_release(_m, i);
        if (err == ECANCELED || err == ENOSYS || err == ENOTCONN) break; // ENOTCONN: the host is gone
        if (err) {
            done = 0;
            usleep(100 * 1000);
            continue;
        }
        KFSBridgeItem *it = [self existingItemFor:o.item];
        if (!it) {
            done = ENOENT; // FSKit holds no item: nothing cached to drop
            continue;
        }
        NSError *e = [self setCacheStateForItem:it
                                      cacheMode:(FSDataCacheMode)((o.action >> 16) & 0xff)
                                  coherencyType:(FSKernelCacheCoherencyType)((o.action >> 8) & 0xff)
                                coherencyAction:(FSKernelCacheCoherencyAction)(o.action & 0xff)];
        done = errnoOfError(e);
    }
    dispatch_semaphore_signal(_pollDone);
}

#pragma mark FSVolumePathConfOperations

- (NSInteger)maximumLinkCount { return 32767; }
- (NSInteger)maximumNameLength { return 255; }
- (BOOL)restrictsOwnershipChanges { return NO; }
- (BOOL)truncatesLongNames { return NO; }
- (NSInteger)maximumFileSizeInBits { return 64; }
- (NSInteger)maximumXattrSize { return 1 << 20; }

#pragma mark FSVolumeOperations

- (FSVolumeSupportedCapabilities *)supportedVolumeCapabilities { return _caps; }

// volumeStatistics is read synchronously, so it asks Go and waits.
- (FSStatFSResult *)volumeStatistics {
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    if (kfs_call(_m, i, KFS_OP_STATISTICS, 0, kSpinNs) == 0) {
        const kfs_statistics_out *o = (const kfs_statistics_out *)s->resp_area;
        uint64_t bs = o->stat.block_size ? o->stat.block_size : 4096;
        _stats.blockSize = (NSInteger)bs;
        if (o->stat.io_size) _stats.ioSize = (NSInteger)o->stat.io_size;
        _stats.totalBlocks = o->stat.total_blocks;
        _stats.availableBlocks = o->stat.available_blocks;
        _stats.freeBlocks = o->stat.free_blocks;
        _stats.usedBlocks = o->stat.total_blocks - o->stat.free_blocks;
        _stats.totalBytes = o->stat.total_blocks * bs;
        _stats.availableBytes = o->stat.available_blocks * bs;
        _stats.freeBytes = o->stat.free_blocks * bs;
        _stats.usedBytes = _stats.totalBytes - _stats.freeBytes;
        _stats.totalFiles = o->stat.total_files;
        _stats.freeFiles = o->stat.free_files;
    }
    kfs_release(_m, i);
    return _stats;
}

- (void)activateWithOptions:(FSTaskOptions *)options replyHandler:(void (^)(FSItem *, NSError *))reply {
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    int err = kfs_call(_m, i, KFS_OP_ACTIVATE, 0, kSpinNs);
    uint64_t root = err ? 0 : ((const kfs_activate_out *)s->resp_area)->root;
    kfs_release(_m, i);
    if (!err) {
        if (@available(macOS 27.0, *)) {
            _polling = YES;
            [NSThread detachNewThreadWithBlock:^{ [self pollInvalidations]; }];
        }
    }
    reply(err ? nil : [self itemFor:root], err ? bposix(err) : nil);
}

- (void)deactivateWithOptions:(FSDeactivateOptions)options replyHandler:(void (^)(NSError *))reply {
    int i = kfs_acquire(_m);
    int err = kfs_call(_m, i, KFS_OP_DEACTIVATE, 0, kSpinNs);
    kfs_release(_m, i);
    if (_polling) {
        // Go ended the long poll before it answered this request; let the
        // poll thread leave the region before the volume goes.
        dispatch_semaphore_wait(_pollDone, dispatch_time(DISPATCH_TIME_NOW, NSEC_PER_SEC));
        _polling = NO;
    }
    // Reads still waiting on Go end with it: give them a moment to answer.
    dispatch_group_wait(_readsInFlight, dispatch_time(DISPATCH_TIME_NOW, NSEC_PER_SEC));
    reply(err ? bposix(err) : nil);
}

- (void)mountWithOptions:(FSTaskOptions *)options replyHandler:(void (^)(NSError *))reply { reply(nil); }

- (void)unmountWithReplyHandler:(void (^)(void))reply { reply(); }

- (void)synchronizeWithFlags:(FSSyncFlags)flags replyHandler:(void (^)(NSError *))reply { reply(nil); }

- (void)getAttributes:(FSItemGetAttributesRequest *)desired
               ofItem:(FSItem *)item
         replyHandler:(void (^)(FSItemAttributes *, NSError *))reply {
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    kfs_get_attr_in *in = (kfs_get_attr_in *)s->req_area;
    in->item = idOf(item);
    in->wanted = (uint64_t)desired.wantedAttributes;
    int err = kfs_call(_m, i, KFS_OP_GET_ATTR, 0, kSpinNs);
    FSItemAttributes *a = nil;
    if (!err) {
        const kfs_get_attr_out *o = (const kfs_get_attr_out *)s->resp_area;
        a = attrsOf(&o->attr, o->attr_mask);
    }
    kfs_release(_m, i);
    reply(a, err ? bposix(err) : nil);
}

- (void)setAttributes:(FSItemSetAttributesRequest *)request
               onItem:(FSItem *)item
         replyHandler:(void (^)(FSItemAttributes *, NSError *))reply {
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    kfs_set_attr_in *in = (kfs_set_attr_in *)s->req_area;
    in->item = idOf(item);
    in->set_mask = setOf(request, &in->set);
    int err = kfs_call(_m, i, KFS_OP_SET_ATTR, 0, kSpinNs);
    FSItemAttributes *a = nil;
    if (!err) {
        const kfs_set_attr_out *o = (const kfs_set_attr_out *)s->resp_area;
        a = attrsOf(&o->attr, o->attr_mask);
        request.consumedAttributes = (FSItemAttribute)in->set_mask;
    }
    kfs_release(_m, i);
    reply(a, err ? bposix(err) : nil);
}

- (void)lookupItemNamed:(FSFileName *)name
            inDirectory:(FSItem *)directory
           replyHandler:(void (^)(FSItem *, FSFileName *, NSError *))reply {
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    kfs_lookup_in *in = (kfs_lookup_in *)s->req_area;
    uint32_t used = 0;
    in->dir = idOf(directory);
    in->name = putName(s, &used, name);
    int err = kfs_call(_m, i, KFS_OP_LOOKUP, used, kSpinNs);
    uint64_t found = err ? 0 : ((const kfs_lookup_out *)s->resp_area)->item;
    kfs_release(_m, i);
    if (err) reply(nil, nil, bposix(err));
    else reply([self itemFor:found], name, nil);
}

- (void)reclaimItem:(FSItem *)item replyHandler:(void (^)(NSError *))reply {
    uint64_t itemID = idOf(item);
    os_unfair_lock_lock(&_lock);
    [_items removeObjectForKey:@(itemID)];
    os_unfair_lock_unlock(&_lock);
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    ((kfs_reclaim_in *)s->req_area)->item = itemID;
    kfs_call(_m, i, KFS_OP_RECLAIM, 0, kSpinNs);
    kfs_release(_m, i);
    reply(nil);
}

- (void)readSymbolicLink:(FSItem *)item replyHandler:(void (^)(FSFileName *, NSError *))reply {
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    ((kfs_read_link_in *)s->req_area)->item = idOf(item);
    int err = kfs_call(_m, i, KFS_OP_READ_LINK, 0, kSpinNs);
    FSFileName *target = err ? nil : nameOf(s, ((const kfs_read_link_out *)s->resp_area)->target);
    kfs_release(_m, i);
    reply(target, err ? bposix(err) : nil);
}

- (void)createItemNamed:(FSFileName *)name
                   type:(FSItemType)type
            inDirectory:(FSItem *)directory
             attributes:(FSItemSetAttributesRequest *)attributes
           replyHandler:(void (^)(FSItem *, FSFileName *, NSError *))reply {
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    kfs_create_in *in = (kfs_create_in *)s->req_area;
    uint32_t used = 0;
    in->dir = idOf(directory);
    in->name = putName(s, &used, name);
    in->type = (uint8_t)type;
    in->set_mask = setOf(attributes, &in->set);
    int err = kfs_call(_m, i, KFS_OP_CREATE, used, kSpinNs);
    uint64_t made = err ? 0 : ((const kfs_create_out *)s->resp_area)->item;
    kfs_release(_m, i);
    if (err) reply(nil, nil, bposix(err));
    else reply([self itemFor:made], name, nil);
}

- (void)createSymbolicLinkNamed:(FSFileName *)name
                    inDirectory:(FSItem *)directory
                     attributes:(FSItemSetAttributesRequest *)attributes
                   linkContents:(FSFileName *)contents
                   replyHandler:(void (^)(FSItem *, FSFileName *, NSError *))reply {
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    kfs_symlink_in *in = (kfs_symlink_in *)s->req_area;
    uint32_t used = 0;
    in->dir = idOf(directory);
    in->name = putName(s, &used, name);
    in->target = putName(s, &used, contents);
    in->set_mask = setOf(attributes, &in->set);
    int err = kfs_call(_m, i, KFS_OP_SYMLINK, used, kSpinNs);
    uint64_t made = err ? 0 : ((const kfs_symlink_out *)s->resp_area)->item;
    kfs_release(_m, i);
    if (err) reply(nil, nil, bposix(err));
    else reply([self itemFor:made], name, nil);
}

- (void)createLinkToItem:(FSItem *)item
                   named:(FSFileName *)name
             inDirectory:(FSItem *)directory
            replyHandler:(void (^)(FSFileName *, NSError *))reply {
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    kfs_link_in *in = (kfs_link_in *)s->req_area;
    uint32_t used = 0;
    in->item = idOf(item);
    in->dir = idOf(directory);
    in->name = putName(s, &used, name);
    int err = kfs_call(_m, i, KFS_OP_LINK, used, kSpinNs);
    kfs_release(_m, i);
    reply(err ? nil : name, err ? bposix(err) : nil);
}

- (void)removeItem:(FSItem *)item
             named:(FSFileName *)name
     fromDirectory:(FSItem *)directory
      replyHandler:(void (^)(NSError *))reply {
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    kfs_remove_in *in = (kfs_remove_in *)s->req_area;
    uint32_t used = 0;
    in->item = idOf(item);
    in->dir = idOf(directory);
    in->name = putName(s, &used, name);
    int err = kfs_call(_m, i, KFS_OP_REMOVE, used, kSpinNs);
    kfs_release(_m, i);
    reply(err ? bposix(err) : nil);
}

- (void)renameItem:(FSItem *)item
       inDirectory:(FSItem *)sourceDirectory
             named:(FSFileName *)sourceName
         toNewName:(FSFileName *)destinationName
       inDirectory:(FSItem *)destinationDirectory
          overItem:(FSItem *)overItem
      replyHandler:(void (^)(FSFileName *, NSError *))reply {
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    kfs_rename_in *in = (kfs_rename_in *)s->req_area;
    uint32_t used = 0;
    in->item = idOf(item);
    in->from_dir = idOf(sourceDirectory);
    in->from = putName(s, &used, sourceName);
    in->to_dir = idOf(destinationDirectory);
    in->to = putName(s, &used, destinationName);
    in->over = overItem ? idOf(overItem) : 0;
    int err = kfs_call(_m, i, KFS_OP_RENAME, used, kSpinNs);
    kfs_release(_m, i);
    reply(err ? nil : destinationName, err ? bposix(err) : nil);
}

- (void)enumerateDirectory:(FSItem *)directory
          startingAtCookie:(FSDirectoryCookie)cookie
                  verifier:(FSDirectoryVerifier)verifier
       providingAttributes:(FSItemGetAttributesRequest *)attributes
               usingPacker:(FSDirectoryEntryPacker *)packer
              replyHandler:(void (^)(FSDirectoryVerifier, NSError *))reply {
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    kfs_enumerate_in *in = (kfs_enumerate_in *)s->req_area;
    in->dir = idOf(directory);
    in->cookie = cookie;
    in->verifier = verifier;
    in->wanted = attributes ? (uint64_t)attributes.wantedAttributes : 0;
    int err = kfs_call(_m, i, KFS_OP_ENUMERATE, 0, kSpinNs);
    FSDirectoryVerifier current = 0;
    if (!err) {
        const kfs_enumerate_out *o = (const kfs_enumerate_out *)s->resp_area;
        current = o->new_verifier;
        // Each entry: header, the attribute record when attributes were asked
        // for, then the name; Entry.size is the whole entry, 8-byte aligned.
        const uint8_t *p = s->var + o->page.off;
        for (uint32_t k = 0; k < o->entries; k++) {
            const kfs_entry *e = (const kfs_entry *)p;
            const uint8_t *rest = p + sizeof(kfs_entry);
            FSItemAttributes *a = nil;
            if (in->wanted) {
                a = attrsOf((const kfs_attr *)rest, in->wanted);
                rest += sizeof(kfs_attr);
            }
            FSFileName *n = [FSFileName nameWithBytes:(const char *)rest length:e->name_len];
            if (![packer packEntryWithName:n itemType:(FSItemType)e->type itemID:e->item nextCookie:e->next_cookie attributes:a])
                break;
            p += e->size;
        }
    }
    kfs_release(_m, i);
    reply(current, err ? bposix(err) : nil);
}

#pragma mark FSVolumeOpenCloseOperations

// openItem:modes:grant: forwards an open to Go and returns its errno; *grant,
// when given, gets the coherency type Go asks the module to grant (macOS 27).
- (int)openItem:(FSItem *)item modes:(FSVolumeOpenModes)modes grant:(uint32_t *)grant {
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    kfs_open_in *in = (kfs_open_in *)s->req_area;
    in->item = idOf(item);
    in->modes = (uint32_t)modes;
    int err = kfs_call(_m, i, KFS_OP_OPEN, 0, kSpinNs);
    if (!err && grant) *grant = ((const kfs_open_out *)s->resp_area)->grant;
    kfs_release(_m, i);
    return err;
}

- (void)openItem:(FSItem *)item withModes:(FSVolumeOpenModes)modes replyHandler:(void (^)(NSError *))reply {
    int err = [self openItem:item modes:modes grant:NULL];
    reply(err ? bposix(err) : nil);
}

- (void)closeItem:(FSItem *)item keepingModes:(FSVolumeOpenModes)modes replyHandler:(void (^)(NSError *))reply {
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    kfs_close_in *in = (kfs_close_in *)s->req_area;
    in->item = idOf(item);
    in->keep = (uint32_t)modes;
    int err = kfs_call(_m, i, KFS_OP_CLOSE, 0, kSpinNs);
    kfs_release(_m, i);
    reply(err ? bposix(err) : nil);
}

#pragma mark FSVolumeReadWriteOperations

// Reads and writes move at most one variable area per request, in a loop.
- (void)readFromFile:(FSItem *)item
              offset:(off_t)offset
              length:(size_t)length
          intoBuffer:(FSMutableFileDataBuffer *)buffer
        replyHandler:(void (^)(size_t, NSError *))reply {
    // A read in KeibiDrop can wait on the network for seconds: a friend's file
    // that is not here yet, or a friend that stopped answering. FSKit hands the
    // volume its next call only after a method returns, so a read that waited
    // here held every stat, listing and save on the volume (F1, 2026-12-13:
    // 10 s for a stat behind one held read). The read answers from _reads.
    dispatch_group_async(_readsInFlight, _reads, ^{
        int i = kfs_acquire(_m);
        kfs_slot *s = kfs_slot_at(_m, i);
        size_t done = 0;
        int err = 0;
        size_t want = MIN(length, buffer.length); // the block's copy: length is read-only here
        while (done < want) {
            kfs_read_in *in = (kfs_read_in *)s->req_area;
            in->item = idOf(item);
            in->offset = offset + (off_t)done;
            in->length = MIN(want - done, (size_t)(1u << 20));
            if ((err = kfs_call(_m, i, KFS_OP_READ, 0, kSpinNs))) break;
            const kfs_read_out *o = (const kfs_read_out *)s->resp_area;
            memcpy((char *)buffer.mutableBytes + done, s->var + o->data.off, o->data.len);
            done += o->data.len;
            if (o->data.len < in->length) break; // end of file
        }
        kfs_release(_m, i);
        if (err) {
            // A failed read gives nothing: a short reply would read as the end of
            // the file.
            reply(0, bposix(err));
            return;
        }
        // Below the size the kernel holds, FSKit does not fill its page past the
        // count we reply, so zero the rest and reply the full length: an app never
        // gets bytes the file system did not give.
        if (done < want) {
            memset((char *)buffer.mutableBytes + done, 0, want - done);
            done = want;
        }
        reply(done, nil);
    });
}

- (void)writeContents:(NSData *)contents
               toFile:(FSItem *)item
             atOffset:(off_t)offset
         replyHandler:(void (^)(size_t, NSError *))reply {
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    size_t done = 0, n = contents.length;
    int err = 0;
    while (done < n) {
        uint32_t used = 0;
        size_t chunk = MIN(n - done, (size_t)(1u << 20));
        kfs_write_in *in = (kfs_write_in *)s->req_area;
        in->item = idOf(item);
        in->offset = offset + (off_t)done;
        in->data = putBytes(s, &used, (const char *)contents.bytes + done, chunk);
        if ((err = kfs_call(_m, i, KFS_OP_WRITE, used, kSpinNs))) break;
        uint64_t w = ((const kfs_write_out *)s->resp_area)->written;
        done += w;
        if (w < chunk) break;
    }
    kfs_release(_m, i);
    reply(done, err && done == 0 ? bposix(err) : nil);
}

#pragma mark FSVolumeXattrOperations

- (BOOL)xattrOperationsInhibited { return NO; }
- (void)setXattrOperationsInhibited:(BOOL)value {}

- (void)getXattrNamed:(FSFileName *)name ofItem:(FSItem *)item replyHandler:(void (^)(NSData *, NSError *))reply {
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    kfs_get_xattr_in *in = (kfs_get_xattr_in *)s->req_area;
    uint32_t used = 0;
    in->item = idOf(item);
    in->name = putName(s, &used, name);
    int err = kfs_call(_m, i, KFS_OP_GET_XATTR, used, kSpinNs);
    NSData *value = nil;
    if (!err) {
        kfs_span v = ((const kfs_get_xattr_out *)s->resp_area)->value;
        value = [NSData dataWithBytes:s->var + v.off length:v.len];
    }
    kfs_release(_m, i);
    reply(value, err ? bposix(err) : nil);
}

- (void)setXattrNamed:(FSFileName *)name
               toData:(NSData *)value
               onItem:(FSItem *)item
               policy:(FSSetXattrPolicy)policy
         replyHandler:(void (^)(NSError *))reply {
    if (value.length > KFS_VAR_SIZE - 4096) {
        reply(bposix(E2BIG));
        return;
    }
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    kfs_set_xattr_in *in = (kfs_set_xattr_in *)s->req_area;
    uint32_t used = 0;
    in->item = idOf(item);
    in->name = putName(s, &used, name);
    in->value = putBytes(s, &used, value.bytes, value.length);
    in->policy = (uint8_t)policy;
    int err = kfs_call(_m, i, KFS_OP_SET_XATTR, used, kSpinNs);
    kfs_release(_m, i);
    reply(err ? bposix(err) : nil);
}

- (void)listXattrsOfItem:(FSItem *)item replyHandler:(void (^)(NSArray<FSFileName *> *, NSError *))reply {
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    ((kfs_list_xattrs_in *)s->req_area)->item = idOf(item);
    int err = kfs_call(_m, i, KFS_OP_LIST_XATTRS, 0, kSpinNs);
    NSMutableArray<FSFileName *> *names = nil;
    if (!err) {
        names = [NSMutableArray array];
        kfs_span sp = ((const kfs_list_xattrs_out *)s->resp_area)->names;
        const char *p = (const char *)s->var + sp.off, *end = p + sp.len;
        while (p < end) {
            size_t n = strnlen(p, (size_t)(end - p));
            if (n) [names addObject:[FSFileName nameWithBytes:p length:n]];
            p += n + 1;
        }
    }
    kfs_release(_m, i);
    reply(names, err ? bposix(err) : nil);
}

#pragma mark FSVolumeAccessCheckOperations

// The kernel checks access from the cached mode, uid and gid, unless the mount
// source asks for this check (+access), which costs a crossing to Go per
// lookup. FSKit reads the switch once, after loadResource.
- (BOOL)isAccessCheckInhibited { return !_accessCheck; }
- (void)setAccessCheckInhibited:(BOOL)value { _accessCheck = !value; }

- (void)checkAccessToItem:(FSItem *)item
          requestedAccess:(FSAccessMask)access
             replyHandler:(void (^)(BOOL, NSError *))reply {
    int i = kfs_acquire(_m);
    kfs_slot *s = kfs_slot_at(_m, i);
    kfs_access_in *in = (kfs_access_in *)s->req_area;
    in->item = idOf(item);
    in->mask = (uint32_t)access;
    int err = kfs_call(_m, i, KFS_OP_ACCESS, 0, kSpinNs);
    BOOL ok = !err && ((const kfs_access_out *)s->resp_area)->allowed;
    kfs_release(_m, i);
    reply(ok, err ? bposix(err) : nil);
}

@end

#pragma mark FSVolumeDataCacheHandler (macOS 27)

// setCacheStateForItem works only on a volume that adopts
// FSVolumeDataCacheHandler. The grant is ReadCache: reads are cached, writes
// reach the file system at once. The category keeps macOS 26 as the target.
API_AVAILABLE(macos(27.0))
@interface KFSBridgeVolume (DataCache) <FSVolumeDataCacheHandler>
@end

API_AVAILABLE(macos(27.0))
@implementation KFSBridgeVolume (DataCache)

// grantFor caps Go's grant (KEIBIFS_GRANT: 0 NoCache, 1 ReadCache) by the
// mode the kernel asks for: nothing is cached for a mode of none.
- (FSKernelCacheCoherencyType)grantFor:(FSDataCacheMode)mode wanted:(uint32_t)wanted {
    if (mode == FSDataCacheModeNone || wanted == FSKernelCacheCoherencyTypeNoCache) return FSKernelCacheCoherencyTypeNoCache;
    return FSKernelCacheCoherencyTypeReadCache;
}

- (void)openItem:(FSItem *)item
           modes:(FSVolumeOpenModes)modes
       cacheMode:(FSDataCacheMode)cacheMode
         context:(FSContext *)context
    replyHandler:(void (^)(FSOpenItemResult *, NSError *))reply {
    uint32_t wanted = FSKernelCacheCoherencyTypeReadCache;
    int err = [self openItem:item modes:modes grant:&wanted];
    if (err) {
        reply(nil, bposix(err));
        return;
    }
    FSKernelCacheCoherencyType grant = [self grantFor:cacheMode wanted:wanted];
    ((KFSBridgeItem *)item).grant = (uint32_t)grant;
    reply([[FSOpenItemResult alloc] initWithGrantedCoherency:grant], nil);
}

- (void)closeItem:(FSItem *)item context:(FSContext *)context replyHandler:(void (^)(void))reply {
    [self closeItem:item keepingModes:0 replyHandler:^(NSError *err) { reply(); }];
}

- (void)upgradeItem:(FSItem *)item
          cacheMode:(FSDataCacheMode)cacheMode
            context:(FSContext *)context
       replyHandler:(void (^)(FSUpgradeItemResult *, NSError *))reply {
    uint32_t wanted = ((KFSBridgeItem *)item).grant;
    reply([[FSUpgradeItemResult alloc] initWithGrantedCoherency:[self grantFor:cacheMode wanted:wanted]], nil);
}

@end


// KFSBridgeVolumeFor makes the bridge volume for a mount source whose last
// path component is <id>+bridge[+access], or returns nil with *error set.
FSVolume *KFSBridgeVolumeFor(NSString *component, NSError **error) {
    NSArray<NSString *> *parts = [component componentsSeparatedByString:@"+"];
    NSString *ident = parts.firstObject;
    NSString *name = [@"74WXJSBRUQ.keibifs/" stringByAppendingString:ident];
    kfs_shm *m = kfs_shm_open(name.UTF8String);
    if (!m) {
        *error = bposix(errno);
        return nil;
    }
    FSVolumeIdentifier *vid = [[FSVolumeIdentifier alloc] initWithUUID:[NSUUID UUID]];
    KFSBridgeVolume *v = [[KFSBridgeVolume alloc] initWithRegion:m volumeID:vid name:[FSFileName nameWithCString:"keibifs"]];
    [v setAccessCheckInhibited:![parts containsObject:@"access"]];
    return v;
}
