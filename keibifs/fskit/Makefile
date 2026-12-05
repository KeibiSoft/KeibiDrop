# Builds and signs the null FSKit module and its host app: make, make register,
# make mount, make umount, make clean. The restricted FSKit entitlement needs a
# provisioning profile; IDENTITY picks the certificate.

IDENTITY ?= Developer ID Application
PROFILE  ?= profiles/keibifs-null.provisionprofile

MNT ?= /tmp/kfsnull-mnt
SRC ?= /tmp/kfsnull-src

BUILD := build
APP   := $(BUILD)/KeibiFS.app
APPEX := $(APP)/Contents/Extensions/KFSNull.appex

CFLAGS := -O2 -Wall -Wextra -Werror -Wno-unused-parameter -mmacosx-version-min=26.0
LSREGISTER := /System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister

.PHONY: all sign register mount umount clean

all: sign

ENTITLEMENTS := null/KFSNull.entitlements

$(APPEX)/Contents/MacOS/KFSNull: null/KFSNull.m null/KFSBridge.m kfs_shm.h gen/kfs_wire.h
	mkdir -p $(@D)
	clang $(CFLAGS) -I. -fobjc-arc -fmodules -fapplication-extension \
		-framework Foundation -framework FSKit -o $@ null/KFSNull.m null/KFSBridge.m

$(APP)/Contents/MacOS/KeibiFS: host/main.c
	mkdir -p $(@D)
	clang $(CFLAGS) -o $@ $<

$(APPEX)/Contents/Info.plist: null/Info.plist
	mkdir -p $(@D)
	plutil -lint $<
	cp $< $@

$(APP)/Contents/Info.plist: host/Info.plist
	mkdir -p $(@D)
	plutil -lint $<
	cp $< $@

$(APPEX)/Contents/embedded.provisionprofile: $(PROFILE)
	mkdir -p $(@D)
	cp $< $@

sign: $(APPEX)/Contents/MacOS/KFSNull $(APPEX)/Contents/Info.plist $(APPEX)/Contents/embedded.provisionprofile \
      $(APP)/Contents/MacOS/KeibiFS $(APP)/Contents/Info.plist
	codesign --force --options runtime --timestamp=none \
		--entitlements $(ENTITLEMENTS) --sign "$(IDENTITY)" $(APPEX)
	codesign --force --options runtime --timestamp=none --sign "$(IDENTITY)" $(APP)
	codesign --verify --deep --strict --verbose=2 $(APP)

# The first pluginkit -a right after lsregister is sometimes lost, and a module
# registered again this way comes back disabled in System Settings.
register: sign
	$(LSREGISTER) -f $(APP)
	pluginkit -a $(APPEX)
	sleep 1
	pluginkit -m -p com.apple.fskit.fsmodule | grep -q com.keibisoft.keibifs.null || pluginkit -a $(APPEX)
	pluginkit -m -v -p com.apple.fskit.fsmodule

# Right after a register, fskit_agent can still hold a connection to the old
# module process and the first mount fails with ExtensionKit error 2.
mount:
	mkdir -p $(SRC) $(MNT)
	mount -t kfsnull $(SRC) $(MNT) || (sleep 1 && mount -t kfsnull $(SRC) $(MNT))

umount:
	umount $(MNT)

clean:
	rm -rf $(BUILD)
