// KFSNull is an FSKit module that answers every call from constants, to measure
// the FSKit floor. The root's kfs.* xattrs serve counters and traces; the mount
// source's '+' switches select experiments (parseFlags).

#import <Foundation/Foundation.h>
#import <FSKit/FSKit.h>
#import <errno.h>
#import <mach/mach_time.h>
#import <stdatomic.h>
#import <stdio.h>
#import <string.h>
#import <sys/mman.h>
#import <sys/resource.h>
#import <sys/xattr.h>
#import <xpc/xpc.h>
#import <unistd.h>
#import <os/os_sync_wait_on_address.h>
#import <pthread.h>

// warm<us>: a thread that spins while calls keep arriving and parks once none
// has arrived for <us>, to keep the cores' clock up through a burst.
static uint64_t gWarmTail;         // mach ticks; 0: off
static _Atomic uint64_t gWarmLast; // mach time of the last call
static _Atomic uint64_t gWarmSeq;  // bumped by every call
static _Atomic uint32_t gWarmParked;

static inline void warmPoke(uint64_t now) {
    if (!gWarmTail) return;
    atomic_store_explicit(&gWarmLast, now, memory_order_relaxed);
    atomic_fetch_add_explicit(&gWarmSeq, 1, memory_order_seq_cst);
    if (atomic_load_explicit(&gWarmParked, memory_order_seq_cst))
        os_sync_wake_by_address_any(&gWarmSeq, 8, OS_SYNC_WAKE_BY_ADDRESS_NONE);
}

static void *warmLoop(void *arg) {
    for (;;) {
        if (mach_absolute_time() - atomic_load_explicit(&gWarmLast, memory_order_relaxed) < gWarmTail) {
#if defined(__x86_64__)
            __builtin_ia32_pause();
#else
            __builtin_arm_yield();
#endif
            continue;
        }
        // Idle: park until the next call. The parked flag is set before the
        // last look at the sequence, and calls bump it before reading the flag.
        uint64_t seq = atomic_load_explicit(&gWarmSeq, memory_order_seq_cst);
        atomic_store_explicit(&gWarmParked, 1, memory_order_seq_cst);
        if (atomic_load_explicit(&gWarmSeq, memory_order_seq_cst) == seq)
            os_sync_wait_on_address(&gWarmSeq, seq, 8, OS_SYNC_WAIT_ON_ADDRESS_NONE);
        atomic_store_explicit(&gWarmParked, 0, memory_order_seq_cst);
    }
    return NULL;
}

static void warmStart(NSInteger us) {
    mach_timebase_info_data_t tb;
    mach_timebase_info(&tb);
    gWarmTail = (uint64_t)us * 1000 * tb.denom / tb.numer;
    atomic_store(&gWarmLast, mach_absolute_time());
    pthread_t t;
    if (pthread_create(&t, NULL, warmLoop, NULL) == 0) pthread_detach(t);
}


enum { kNumFiles = 1000, kSmallSize = 4096, kFirstEntryWithAttrs = 2, kFirstFileEntry = 4 };
static const uint64_t kBigSize = 1ull << 30;
static const FSItemID kIDBig = 16, kIDSink = 17, kIDLinkBig = 18, kIDLinkF1 = 19, kIDFirstFile = 1024;
static const char *const kLinkBigTarget = "/tmp/kfs-apfs/big", *const kLinkF1Target = "/tmp/kfs-apfs/f1";

enum {
    cLookup, cGetattr, cSetattr, cEnumerate, cOpen, cClose, cRead, cWrite, cXattr, cReclaim,
    cSync, cReadlink, cCreate, cSymlink, cLink, cRemove, cRename,
    cLookupMiss, cReadBytes, cWriteBytes, cPacked, // amounts, not calls
    cCount
};
static const char *const kCounterNames[cCount] = {
    "lookup", "getattr", "setattr", "enumerate", "open", "close", "read", "write", "xattr", "reclaim",
    "sync", "readlink", "create", "symlink", "link", "remove", "rename",
    "lookupmiss", "readbytes", "writebytes", "packed",
};
static _Atomic uint64_t gCalls[cCount], gWork[cCount], gReply[cCount];

typedef struct {
    uint64_t op, entry, work, reply;
} KFSTrace;
enum { kTraceCap = 1 << 16, kTraceChunk = 128 };
static KFSTrace gTrace[kTraceCap];
static _Atomic uint64_t gTraceN;
static BOOL gTracing;

enum { kMissCap = 32, kMissName = 64 };
static struct { FSItemID dir; char name[kMissName]; } gMiss[kMissCap];
static _Atomic uint64_t gMissN;

static void recordMiss(FSItemID dir, NSData *name) {
    uint64_t i = atomic_fetch_add_explicit(&gMissN, 1, memory_order_relaxed) % kMissCap;
    size_t n = MIN(name.length, (NSUInteger)kMissName - 1);
    gMiss[i].dir = dir;
    memcpy(gMiss[i].name, name.bytes, n);
    gMiss[i].name[n] = 0;
}

static inline void add(int c, uint64_t v) { atomic_fetch_add_explicit(&gCalls[c], v, memory_order_relaxed); }

// wanted: the attribute sets FSKit asks for, per call kind. Keys
// are mask+1 so that 0 marks a free entry.
enum { kWantedGetattr, kWantedEnumerate, kWantedKinds, kWantedCap = 32 };
static struct { _Atomic uint64_t key, n; } gWanted[kWantedKinds][kWantedCap];
static BOOL gWantedOn;

static void noteWanted(int kind, FSItemAttribute mask) {
    if (!gWantedOn) return;
    uint64_t key = (uint64_t)mask + 1;
    for (int i = 0; i < kWantedCap; i++) {
        uint64_t cur = 0;
        if (atomic_compare_exchange_strong(&gWanted[kind][i].key, &cur, key) || cur == key) {
            atomic_fetch_add_explicit(&gWanted[kind][i].n, 1, memory_order_relaxed);
            return;
        }
    }
}
static inline NSError *posix(int e) { return fs_errorForPOSIXError(e); }

static void record(int c, uint64_t t0, uint64_t t1, uint64_t t2) {
    atomic_fetch_add_explicit(&gWork[c], t1 - t0, memory_order_relaxed);
    atomic_fetch_add_explicit(&gReply[c], t2 - t1, memory_order_relaxed);
    if (!gTracing) return;
    uint64_t i = atomic_fetch_add_explicit(&gTraceN, 1, memory_order_relaxed);
    if (i < kTraceCap) gTrace[i] = (KFSTrace){(uint64_t)c, t0, t1, t2};
}

// ENTER at the top of a handler, WORK(c) right before the reply, DONE(c)
// right after it.
#define ENTER                                                                                    \
    uint64_t t0_ = mach_absolute_time(), t1_ = 0;                                               \
    warmPoke(t0_)
#define WORK(c)                                                                                  \
    do {                                                                                         \
        t1_ = mach_absolute_time();                                                              \
        add(c, 1);                                                                               \
    } while (0)
#define DONE(c) record(c, t0_, t1_, mach_absolute_time())

extern int NSExtensionMain(int argc, char *argv[]);
extern FSVolume *KFSBridgeVolumeFor(NSString *component, NSError **error);

int main(int argc, char *argv[]) { return NSExtensionMain(argc, argv); }

typedef struct {
    BOOL noOpenClose, noXattr, limitedXattr, trace, xtx;
    int prefault; // 0 none, 1 mlock, 2 madvise WILLNEED
    NSInteger warmUs; // 0: no warm thread
    BOOL wanted, bridge;
    NSInteger ioMiB;
} KFSFlags;

static KFSFlags parseFlags(NSString *name) {
    KFSFlags f = {.ioMiB = 1};
    for (NSString *t in [name componentsSeparatedByString:@"+"]) {
        if ([t isEqualToString:@"noopen"]) f.noOpenClose = YES;
        else if ([t isEqualToString:@"noxattr"]) f.noXattr = YES;
        else if ([t isEqualToString:@"limxattr"]) f.limitedXattr = YES;
        else if ([t isEqualToString:@"trace"]) f.trace = YES;
        else if ([t isEqualToString:@"xtx"]) f.xtx = YES;
        else if ([t isEqualToString:@"mlock"]) f.prefault = 1;
        else if ([t isEqualToString:@"willneed"]) f.prefault = 2;
        else if ([t isEqualToString:@"wanted"]) f.wanted = YES;
        else if ([t isEqualToString:@"bridge"]) f.bridge = YES;
        else if ([t hasPrefix:@"warm"] && t.length > 4) f.warmUs = MAX(1, [[t substringFromIndex:4] integerValue]);
        else if ([t hasPrefix:@"io"] && t.length > 2) f.ioMiB = MAX(1, [[t substringFromIndex:2] integerValue]);
    }
    return f;
}

@interface KFSNullItem : FSItem
@property (nonatomic, readonly) FSItemID itemID;
@property (nonatomic, readonly) FSItemType kind;
@property (nonatomic, readonly) uint64_t size;
@end

@implementation KFSNullItem
- (instancetype)initWithID:(FSItemID)itemID kind:(FSItemType)kind size:(uint64_t)size {
    if ((self = [super init])) {
        _itemID = itemID;
        _kind = kind;
        _size = size;
    }
    return self;
}
@end

// fill writes the attributes of it into a. Every call writes all fields;
// FSKit takes the ones it asked for.
static void fill(FSItemAttributes *a, KFSNullItem *it) {
    const struct timespec t = {1767225600, 0}; // 2026-01-01T00:00:00Z
    BOOL dir = it.kind == FSItemTypeDirectory;
    a.uid = getuid();
    a.gid = getgid();
    a.type = it.kind;
    a.mode = (dir || it.kind == FSItemTypeSymlink) ? 0755 : (it.itemID == kIDSink ? 0666 : 0644);
    a.linkCount = dir ? 2 : 1;
    a.flags = 0;
    a.size = it.size;
    a.allocSize = it.size;
    a.fileID = it.itemID;
    a.parentID = it.itemID == FSItemIDRootDirectory ? FSItemIDParentOfRoot : FSItemIDRootDirectory;
    a.accessTime = t;
    a.modifyTime = t;
    a.changeTime = t;
    a.birthTime = t;
}

@interface KFSNullVolume : FSVolume <FSVolumeOperations, FSVolumeOpenCloseOperations,
                                     FSVolumeReadWriteOperations, FSVolumeXattrOperations>
- (instancetype)initWithVolumeID:(FSVolumeIdentifier *)volumeID
                      volumeName:(FSFileName *)volumeName
                           flags:(KFSFlags)flags;
@end

@implementation KFSNullVolume {
    KFSFlags _flags;
    KFSNullItem *_root, *_big, *_sink, *_linkBig, *_linkF1;
    NSArray<KFSNullItem *> *_files;
    NSArray<FSFileName *> *_names; // by directory position: ".", "..", "big", "sink", "f0", ...
    FSFileName *_countersName, *_resetName, *_traceNName, *_missesName, *_wantedName;
    FSStatFSResult *_stats;
    FSVolumeSupportedCapabilities *_caps;
}

- (instancetype)initWithVolumeID:(FSVolumeIdentifier *)volumeID
                      volumeName:(FSFileName *)volumeName
                           flags:(KFSFlags)flags {
    if (!(self = [super initWithVolumeID:volumeID volumeName:volumeName])) return nil;
    _flags = flags;
    gTracing = flags.trace;
    gWantedOn = flags.wanted;
    _root = [[KFSNullItem alloc] initWithID:FSItemIDRootDirectory kind:FSItemTypeDirectory size:0];
    _big = [[KFSNullItem alloc] initWithID:kIDBig kind:FSItemTypeFile size:kBigSize];
    _sink = [[KFSNullItem alloc] initWithID:kIDSink kind:FSItemTypeFile size:0];
    _linkBig = [[KFSNullItem alloc] initWithID:kIDLinkBig kind:FSItemTypeSymlink size:strlen(kLinkBigTarget)];
    _linkF1 = [[KFSNullItem alloc] initWithID:kIDLinkF1 kind:FSItemTypeSymlink size:strlen(kLinkF1Target)];

    NSMutableArray *files = [NSMutableArray arrayWithCapacity:kNumFiles];
    NSMutableArray *names = [NSMutableArray arrayWithCapacity:kFirstFileEntry + kNumFiles];
    static const char *const fixed[kFirstFileEntry] = {".", "..", "big", "sink"};
    for (int i = 0; i < kFirstFileEntry; i++) [names addObject:[FSFileName nameWithCString:fixed[i]]];
    for (int i = 0; i < kNumFiles; i++) {
        char n[16];
        snprintf(n, sizeof n, "f%d", i);
        [names addObject:[FSFileName nameWithCString:n]];
        [files addObject:[[KFSNullItem alloc] initWithID:kIDFirstFile + (FSItemID)i kind:FSItemTypeFile size:kSmallSize]];
    }
    _files = files;
    _names = names;
    _countersName = [FSFileName nameWithCString:"kfs.counters"];
    _resetName = [FSFileName nameWithCString:"kfs.reset"];
    _traceNName = [FSFileName nameWithCString:"kfs.tracen"];
    _missesName = [FSFileName nameWithCString:"kfs.misses"];
    _wantedName = [FSFileName nameWithCString:"kfs.wanted"];

    _stats = [[FSStatFSResult alloc] initWithFileSystemTypeName:@"kfsnull"];
    _stats.blockSize = 4096;
    _stats.ioSize = flags.ioMiB << 20;
    _stats.totalBlocks = (kBigSize >> 12) + kNumFiles;
    _stats.usedBlocks = _stats.totalBlocks;
    _stats.totalFiles = kFirstFileEntry + kNumFiles;

    _caps = [[FSVolumeSupportedCapabilities alloc] init];
    _caps.supportsPersistentObjectIDs = YES;
    _caps.supports64BitObjectIDs = YES;
    _caps.supports2TBFiles = YES;
    _caps.supportsFastStatFS = YES;
    _caps.caseFormat = FSVolumeCaseFormatSensitive;
    return self;
}

// Limited-xattr mode exists only when the switch is on: FSKit assumes it
// whenever the volume answers supportedXattrNamesForItem:.
- (BOOL)respondsToSelector:(SEL)sel {
    if (sel == @selector(supportedXattrNamesForItem:)) return _flags.limitedXattr;
    return [super respondsToSelector:sel];
}

- (BOOL)isOpenCloseInhibited { return _flags.noOpenClose; }
- (void)setOpenCloseInhibited:(BOOL)value { _flags.noOpenClose = value; }
- (BOOL)xattrOperationsInhibited { return _flags.noXattr; }
- (void)setXattrOperationsInhibited:(BOOL)value { _flags.noXattr = value; }

- (KFSNullItem *)itemAtPosition:(NSUInteger)p {
    switch (p) {
    case 0:
    case 1: return _root;
    case 2: return _big;
    case 3: return _sink;
    default: return _files[p - kFirstFileEntry];
    }
}

// itemNamed parses "big", "sink" or "f<n>" without allocating.
- (KFSNullItem *)itemNamed:(NSData *)data {
    const char *b = data.bytes;
    NSUInteger n = data.length;
    if (n == 3 && memcmp(b, "big", 3) == 0) return _big;
    if (n == 4 && memcmp(b, "sink", 4) == 0) return _sink;
    if (n == 4 && memcmp(b, "lbig", 4) == 0) return _linkBig;
    if (n == 3 && memcmp(b, "lf1", 3) == 0) return _linkF1;
    if (n < 2 || n > 4 || b[0] != 'f' || (n > 2 && b[1] == '0')) return nil;
    NSUInteger i = 0;
    for (NSUInteger k = 1; k < n; k++) {
        if (b[k] < '0' || b[k] > '9') return nil;
        i = i * 10 + (NSUInteger)(b[k] - '0');
    }
    return i < kNumFiles ? _files[i] : nil;
}

// countersData has a fixed length: getxattr callers first ask for the size,
// and that call itself bumps a counter.
- (NSData *)countersData {
    static mach_timebase_info_data_t tb;
    if (tb.denom == 0) mach_timebase_info(&tb);
    NSMutableString *s = [NSMutableString string];
    for (int c = 0; c < cCount; c++) {
        uint64_t calls = atomic_load_explicit(&gCalls[c], memory_order_relaxed);
        uint64_t work = atomic_load_explicit(&gWork[c], memory_order_relaxed) * tb.numer / tb.denom;
        uint64_t reply = atomic_load_explicit(&gReply[c], memory_order_relaxed) * tb.numer / tb.denom;
        [s appendFormat:@"%-10s %20llu %20llu %20llu\n", kCounterNames[c], calls, work, reply];
    }
    struct rusage ru;
    getrusage(RUSAGE_SELF, &ru);
    [s appendFormat:@"%-10s %20llu %20llu %20llu\n", "minflt", (uint64_t)ru.ru_minflt, 0ull, 0ull];
    [s appendFormat:@"%-10s %20llu %20llu %20llu\n", "majflt", (uint64_t)ru.ru_majflt, 0ull, 0ull];
    return [s dataUsingEncoding:NSUTF8StringEncoding];
}

// instrument answers the root's instrument xattrs, or nil for any other name.
- (NSData *)instrument:(NSData *)name {
    if ([name isEqualToData:_countersName.data]) return [self countersData];
    if ([name isEqualToData:_wantedName.data]) {
        static const char *const kinds[kWantedKinds] = {"getattr", "enumerate"};
        NSMutableString *out = [NSMutableString string];
        for (int k = 0; k < kWantedKinds; k++) {
            for (int i = 0; i < kWantedCap; i++) {
                uint64_t key = atomic_load_explicit(&gWanted[k][i].key, memory_order_relaxed);
                if (key == 0) break;
                [out appendFormat:@"%s 0x%05llx %llu\n", kinds[k], key - 1,
                                  atomic_load_explicit(&gWanted[k][i].n, memory_order_relaxed)];
            }
        }
        return [out dataUsingEncoding:NSUTF8StringEncoding];
    }
    if ([name isEqualToData:_missesName.data]) {
        NSMutableString *out = [NSMutableString string];
        uint64_t n = atomic_load_explicit(&gMissN, memory_order_relaxed);
        for (uint64_t i = n > kMissCap ? n - kMissCap : 0; i < n; i++) {
            [out appendFormat:@"dir=%llu name=%s\n", (uint64_t)gMiss[i % kMissCap].dir, gMiss[i % kMissCap].name];
        }
        return [out dataUsingEncoding:NSUTF8StringEncoding];
    }
    if ([name isEqualToData:_traceNName.data]) {
        uint64_t n = MIN(atomic_load_explicit(&gTraceN, memory_order_relaxed), (uint64_t)kTraceCap);
        return [[NSString stringWithFormat:@"%20llu", n] dataUsingEncoding:NSUTF8StringEncoding];
    }
    static const char prefix[] = "kfs.trace.";
    if (name.length > sizeof prefix - 1 && memcmp(name.bytes, prefix, sizeof prefix - 1) == 0) {
        NSString *k = [[NSString alloc] initWithBytes:(const char *)name.bytes + sizeof prefix - 1
                                               length:name.length - (sizeof prefix - 1)
                                             encoding:NSUTF8StringEncoding];
        uint64_t n = MIN(atomic_load_explicit(&gTraceN, memory_order_relaxed), (uint64_t)kTraceCap);
        uint64_t first = (uint64_t)k.longLongValue * kTraceChunk;
        if (first >= n) return [NSData data];
        uint64_t count = MIN((uint64_t)kTraceChunk, n - first);
        return [NSData dataWithBytes:&gTrace[first] length:count * sizeof(KFSTrace)];
    }
    return nil;
}

#pragma mark FSVolumePathConfOperations

- (NSInteger)maximumLinkCount { return 1; }
- (NSInteger)maximumNameLength { return 255; }
- (BOOL)restrictsOwnershipChanges { return YES; }
- (BOOL)truncatesLongNames { return NO; }
- (NSInteger)maximumFileSizeInBits { return 64; }
- (NSInteger)maximumXattrSize { return 1 << 16; }

#pragma mark FSVolumeOperations

- (FSVolumeSupportedCapabilities *)supportedVolumeCapabilities { return _caps; }
- (FSStatFSResult *)volumeStatistics { return _stats; }

- (void)activateWithOptions:(FSTaskOptions *)options replyHandler:(void (^)(FSItem *, NSError *))reply {
    if (_flags.xtx) xpc_transaction_begin();
    reply(_root, nil);
}

- (void)deactivateWithOptions:(FSDeactivateOptions)options replyHandler:(void (^)(NSError *))reply {
    if (_flags.xtx) xpc_transaction_end();
    reply(nil);
}

- (void)mountWithOptions:(FSTaskOptions *)options replyHandler:(void (^)(NSError *))reply {
    reply(nil);
}

- (void)unmountWithReplyHandler:(void (^)(void))reply {
    reply();
}

- (void)synchronizeWithFlags:(FSSyncFlags)flags replyHandler:(void (^)(NSError *))reply {
    ENTER;
    WORK(cSync);
    reply(nil);
    DONE(cSync);
}

- (void)getAttributes:(FSItemGetAttributesRequest *)desired
               ofItem:(FSItem *)item
         replyHandler:(void (^)(FSItemAttributes *, NSError *))reply {
    ENTER;
    noteWanted(kWantedGetattr, desired.wantedAttributes);
    FSItemAttributes *a = [[FSItemAttributes alloc] init];
    fill(a, (KFSNullItem *)item);
    WORK(cGetattr);
    reply(a, nil);
    DONE(cGetattr);
}

- (void)setAttributes:(FSItemSetAttributesRequest *)request
               onItem:(FSItem *)item
         replyHandler:(void (^)(FSItemAttributes *, NSError *))reply {
    ENTER;
    FSItemAttributes *a = nil;
    if (item == _sink) {
        a = [[FSItemAttributes alloc] init];
        fill(a, _sink);
    }
    WORK(cSetattr);
    reply(a, a ? nil : posix(EROFS));
    DONE(cSetattr);
}

- (void)lookupItemNamed:(FSFileName *)name
            inDirectory:(FSItem *)directory
           replyHandler:(void (^)(FSItem *, FSFileName *, NSError *))reply {
    ENTER;
    KFSNullItem *it = directory == _root ? [self itemNamed:name.data] : nil;
    if (!it) {
        add(cLookupMiss, 1);
        recordMiss(((KFSNullItem *)directory).itemID, name.data);
    }
    WORK(cLookup);
    if (it) reply(it, name, nil);
    else reply(nil, nil, posix(ENOENT));
    DONE(cLookup);
}

- (void)reclaimItem:(FSItem *)item replyHandler:(void (^)(NSError *))reply {
    ENTER;
    WORK(cReclaim);
    reply(nil);
    DONE(cReclaim);
}

- (void)readSymbolicLink:(FSItem *)item replyHandler:(void (^)(FSFileName *, NSError *))reply {
    ENTER;
    const char *target = item == _linkBig ? kLinkBigTarget : item == _linkF1 ? kLinkF1Target : NULL;
    FSFileName *name = target ? [FSFileName nameWithCString:target] : nil;
    WORK(cReadlink);
    reply(name, name ? nil : posix(EINVAL));
    DONE(cReadlink);
}

- (void)createItemNamed:(FSFileName *)name
                   type:(FSItemType)type
            inDirectory:(FSItem *)directory
             attributes:(FSItemSetAttributesRequest *)attributes
           replyHandler:(void (^)(FSItem *, FSFileName *, NSError *))reply {
    ENTER;
    WORK(cCreate);
    reply(nil, nil, posix(EROFS));
    DONE(cCreate);
}

- (void)createSymbolicLinkNamed:(FSFileName *)name
                    inDirectory:(FSItem *)directory
                     attributes:(FSItemSetAttributesRequest *)attributes
                   linkContents:(FSFileName *)contents
                   replyHandler:(void (^)(FSItem *, FSFileName *, NSError *))reply {
    ENTER;
    WORK(cSymlink);
    reply(nil, nil, posix(EROFS));
    DONE(cSymlink);
}

- (void)createLinkToItem:(FSItem *)item
                   named:(FSFileName *)name
             inDirectory:(FSItem *)directory
            replyHandler:(void (^)(FSFileName *, NSError *))reply {
    ENTER;
    WORK(cLink);
    reply(nil, posix(EROFS));
    DONE(cLink);
}

- (void)removeItem:(FSItem *)item
             named:(FSFileName *)name
     fromDirectory:(FSItem *)directory
      replyHandler:(void (^)(NSError *))reply {
    ENTER;
    WORK(cRemove);
    reply(posix(EROFS));
    DONE(cRemove);
}

- (void)renameItem:(FSItem *)item
          inDirectory:(FSItem *)sourceDirectory
                named:(FSFileName *)sourceName
            toNewName:(FSFileName *)destinationName
          inDirectory:(FSItem *)destinationDirectory
             overItem:(FSItem *)overItem
         replyHandler:(void (^)(FSFileName *, NSError *))reply {
    ENTER;
    WORK(cRename);
    reply(nil, posix(EROFS));
    DONE(cRename);
}

- (void)enumerateDirectory:(FSItem *)directory
          startingAtCookie:(FSDirectoryCookie)cookie
                  verifier:(FSDirectoryVerifier)verifier
       providingAttributes:(FSItemGetAttributesRequest *)attributes
               usingPacker:(FSDirectoryEntryPacker *)packer
              replyHandler:(void (^)(FSDirectoryVerifier, NSError *))reply {
    ENTER;
    if (attributes) noteWanted(kWantedEnumerate, attributes.wantedAttributes);
    const NSUInteger end = kFirstFileEntry + kNumFiles;
    NSUInteger p = (NSUInteger)cookie;
    if (attributes && p < kFirstEntryWithAttrs) p = kFirstEntryWithAttrs; // no "." or ".." with attributes
    if (p > end) {
        WORK(cEnumerate);
        reply(0, [NSError errorWithDomain:FSKitErrorDomain code:FSErrorInvalidDirectoryCookie userInfo:nil]);
        DONE(cEnumerate);
        return;
    }
    NSUInteger packed = 0;
    for (; p < end; p++) {
        KFSNullItem *it = [self itemAtPosition:p];
        FSItemAttributes *a = nil;
        if (attributes) {
            a = [[FSItemAttributes alloc] init];
            fill(a, it);
        }
        if (![packer packEntryWithName:_names[p]
                              itemType:it.kind
                                itemID:it.itemID
                            nextCookie:p + 1
                            attributes:a]) {
            break;
        }
        packed++;
    }
    add(cPacked, packed);
    WORK(cEnumerate);
    reply(1, nil);
    DONE(cEnumerate);
}

#pragma mark FSVolumeOpenCloseOperations

- (void)openItem:(FSItem *)item withModes:(FSVolumeOpenModes)modes replyHandler:(void (^)(NSError *))reply {
    ENTER;
    WORK(cOpen);
    reply(nil);
    DONE(cOpen);
}

- (void)closeItem:(FSItem *)item keepingModes:(FSVolumeOpenModes)modes replyHandler:(void (^)(NSError *))reply {
    ENTER;
    WORK(cClose);
    reply(nil);
    DONE(cClose);
}

#pragma mark FSVolumeReadWriteOperations

- (void)readFromFile:(FSItem *)item
              offset:(off_t)offset
              length:(size_t)length
          intoBuffer:(FSMutableFileDataBuffer *)buffer
        replyHandler:(void (^)(size_t, NSError *))reply {
    ENTER;
    uint64_t size = ((KFSNullItem *)item).size;
    size_t n = 0;
    NSError *err = nil;
    if (offset < 0) {
        err = posix(EINVAL);
    } else if ((uint64_t)offset < size) {
        n = length;
        if (n > size - (uint64_t)offset) n = (size_t)(size - (uint64_t)offset);
        if (n > buffer.length) n = buffer.length;
        if (_flags.prefault) {
            uintptr_t page = (uintptr_t)getpagesize();
            uintptr_t lo = (uintptr_t)buffer.mutableBytes & ~(page - 1);
            size_t len = (size_t)((uintptr_t)buffer.mutableBytes + n - lo);
            if (_flags.prefault == 1) {
                if (mlock((void *)lo, len) == 0) munlock((void *)lo, len);
            } else {
                madvise((void *)lo, len, MADV_WILLNEED);
            }
        }
        memset(buffer.mutableBytes, 'k', n);
    }
    add(cReadBytes, n);
    WORK(cRead);
    reply(n, err);
    DONE(cRead);
}

- (void)writeContents:(NSData *)contents
               toFile:(FSItem *)item
             atOffset:(off_t)offset
         replyHandler:(void (^)(size_t, NSError *))reply {
    ENTER;
    BOOL ok = item == _sink;
    add(cWriteBytes, ok ? contents.length : 0);
    WORK(cWrite);
    if (ok) reply(contents.length, nil);
    else reply(0, posix(EROFS));
    DONE(cWrite);
}

#pragma mark FSVolumeXattrOperations

- (NSArray<FSFileName *> *)supportedXattrNamesForItem:(FSItem *)item {
    return item == _root ? @[ _countersName, _resetName ] : @[];
}

- (void)getXattrNamed:(FSFileName *)name ofItem:(FSItem *)item replyHandler:(void (^)(NSData *, NSError *))reply {
    ENTER;
    NSData *d = item == _root ? [self instrument:name.data] : nil;
    WORK(cXattr);
    reply(d, d ? nil : posix(ENOATTR));
    DONE(cXattr);
}

- (void)setXattrNamed:(FSFileName *)name
               toData:(NSData *)value
               onItem:(FSItem *)item
               policy:(FSSetXattrPolicy)policy
         replyHandler:(void (^)(NSError *))reply {
    ENTER;
    BOOL reset = item == _root && [name.data isEqualToData:_resetName.data];
    if (reset) {
        for (int c = 0; c < cCount; c++) {
            atomic_store_explicit(&gCalls[c], 0, memory_order_relaxed);
            atomic_store_explicit(&gWork[c], 0, memory_order_relaxed);
            atomic_store_explicit(&gReply[c], 0, memory_order_relaxed);
        }
        atomic_store_explicit(&gTraceN, 0, memory_order_relaxed);
        for (int k = 0; k < kWantedKinds; k++)
            for (int i = 0; i < kWantedCap; i++) {
                atomic_store_explicit(&gWanted[k][i].key, 0, memory_order_relaxed);
                atomic_store_explicit(&gWanted[k][i].n, 0, memory_order_relaxed);
            }
    }
    WORK(cXattr);
    reply(reset ? nil : posix(EROFS));
    DONE(cXattr);
}

- (void)listXattrsOfItem:(FSItem *)item replyHandler:(void (^)(NSArray<FSFileName *> *, NSError *))reply {
    ENTER;
    NSArray *names = item == _root ? @[ _countersName ] : @[];
    WORK(cXattr);
    reply(names, nil);
    DONE(cXattr);
}

@end

@interface KFSNullFileSystem : FSUnaryFileSystem <FSUnaryFileSystemOperations>
@end

@implementation KFSNullFileSystem

- (void)probeResource:(FSResource *)resource replyHandler:(void (^)(FSProbeResult *, NSError *))reply {
    FSContainerIdentifier *cid = [[FSContainerIdentifier alloc] initWithUUID:[NSUUID UUID]];
    reply([FSProbeResult usableProbeResultWithName:@"kfsnull" containerID:cid], nil);
}

- (void)loadResource:(FSResource *)resource
             options:(FSTaskOptions *)options
        replyHandler:(void (^)(FSVolume *, NSError *))reply {
    KFSFlags flags = {.ioMiB = 1};
    if ([resource isKindOfClass:[FSPathURLResource class]]) {
        NSString *component = ((FSPathURLResource *)resource).url.lastPathComponent;
        flags = parseFlags(component);
        if (flags.bridge) {
            NSError *err = nil;
            FSVolume *v = KFSBridgeVolumeFor(component, &err);
            self.containerStatus = FSContainerStatus.ready;
            reply(v, v ? nil : err);
            return;
        }
        if (flags.warmUs) warmStart(flags.warmUs);
    }
    self.containerStatus = FSContainerStatus.ready;
    FSVolumeIdentifier *vid = [[FSVolumeIdentifier alloc] initWithUUID:[NSUUID UUID]];
    reply([[KFSNullVolume alloc] initWithVolumeID:vid volumeName:[FSFileName nameWithCString:"kfsnull"] flags:flags], nil);
}

- (void)unloadResource:(FSResource *)resource options:(FSTaskOptions *)options replyHandler:(void (^)(NSError *))reply {
    reply(nil);
}

@end
