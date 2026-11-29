// fskit_client_darwin.m
//
// Copyright 2026 KeibiSoft S.R.L.
// SPDX-License-Identifier: AGPL-3.0-only
//
// FSKit's client calls for fskit_client.go: whether a module is installed and
// switched on, and the pane that switches it. FSKit loads at run time, so a
// binary starts without it. Manual retain and release: no ARC flag.

#import <Foundation/Foundation.h>
#import <FSKit/FSKit.h>
#include <dlfcn.h>

#if __MAC_OS_X_VERSION_MAX_ALLOWED < 270000
// The macOS 26 SDK does not declare this macOS 27 method; the @available
// check below keeps the call to systems that have it.
@interface FSClient (KFSBelow27)
- (BOOL)openFileSystemExtensionsSettings;
@end
#endif

// fsClient returns FSKit's shared FSClient, or nil without FSKit.
API_AVAILABLE(macos(15.4))
static FSClient *fsClient(void) {
    static void *lib;
    if (!lib) lib = dlopen("/System/Library/Frameworks/FSKit.framework/FSKit", RTLD_LAZY | RTLD_LOCAL);
    Class cls = lib ? NSClassFromString(@"FSClient") : Nil;
    return cls ? [(id)cls sharedInstance] : nil;
}

// kfs_module_state asks FSKit for module id: 0 absent, 1 off, 2 on, -1 no
// answer in 5 s. FSKit lists it only to a caller signed by the same team. The
// copied completion block keeps its state alive for a late answer.
int kfs_module_state(const char *id) {
    if (@available(macOS 15.4, *)) {
        __block int state = 0;
        int rc = 0;
        @autoreleasepool {
            FSClient *client = fsClient();
            if (client) {
                NSString *want = [NSString stringWithUTF8String:id];
                dispatch_semaphore_t done = dispatch_semaphore_create(0);
                [client fetchInstalledExtensionsWithCompletionHandler:^(NSArray<FSModuleIdentity *> *mods, NSError *err) {
                    for (FSModuleIdentity *m in mods) {
                        if ([m.bundleIdentifier isEqualToString:want]) {
                            state = m.isEnabled ? 2 : 1;
                            break;
                        }
                    }
                    dispatch_semaphore_signal(done);
                }];
                rc = dispatch_semaphore_wait(done, dispatch_time(DISPATCH_TIME_NOW, 5 * NSEC_PER_SEC)) != 0 ? -1 : state;
                dispatch_release(done);
            }
        }
        return rc;
    }
    return 0;
}

// kfs_open_extensions_settings opens System Settings at the File System
// Extensions list (macOS 27 and later); 1 when it opened.
int kfs_open_extensions_settings(void) {
    if (@available(macOS 27.0, *)) {
        @autoreleasepool {
            FSClient *client = fsClient();
            return client && [client openFileSystemExtensionsSettings] ? 1 : 0;
        }
    }
    return 0;
}
