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

.PHONY: all sign register mount umount clean product product-sign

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

# The module that ships inside KeibiDrop.app: the same code under the product
# bundle ID and file system type, signed with the product's profile, for one
# slice. The app embeds it as Contents/Extensions/KeibiDropFS.appex.
#   make product ARCH=arm64 VERSION=0.6.0 TIMESTAMP=--timestamp
PRODUCT_ID      ?= com.keibisoft.keibidrop.fs
PRODUCT_TYPE    ?= keibidrop
PRODUCT_PROFILE ?= profiles/keibidrop-fs.provisionprofile
ARCH            ?= $(shell uname -m)
VERSION         ?= 0.0.0
TIMESTAMP       ?= --timestamp=none
PRODUCT_DIR     := $(BUILD)/product-$(ARCH)
PRODUCT_APPEX   := $(PRODUCT_DIR)/KeibiDropFS.appex
PRODUCT_ENT     := $(PRODUCT_DIR)/KeibiDropFS.entitlements
PLISTBUDDY      := /usr/libexec/PlistBuddy

product: null/KFSNull.m null/KFSBridge.m kfs_shm.h gen/kfs_wire.h null/Info.plist $(ENTITLEMENTS) $(PRODUCT_PROFILE)
	rm -rf $(PRODUCT_APPEX)
	mkdir -p $(PRODUCT_APPEX)/Contents/MacOS
	clang $(CFLAGS) -arch $(ARCH) -I. -fobjc-arc -fmodules -fapplication-extension \
		-framework Foundation -framework FSKit -o $(PRODUCT_APPEX)/Contents/MacOS/KeibiDropFS null/KFSNull.m null/KFSBridge.m
	cp null/Info.plist $(PRODUCT_APPEX)/Contents/Info.plist
	$(PLISTBUDDY) -c "Set :CFBundleIdentifier $(PRODUCT_ID)" \
		-c "Set :CFBundleExecutable KeibiDropFS" \
		-c "Set :CFBundleShortVersionString $(VERSION)" \
		-c "Set :CFBundleVersion $(VERSION)" \
		-c "Set :EXAppExtensionAttributes:FSShortName $(PRODUCT_TYPE)" $(PRODUCT_APPEX)/Contents/Info.plist
	plutil -lint $(PRODUCT_APPEX)/Contents/Info.plist
	cp $(ENTITLEMENTS) $(PRODUCT_ENT)
	$(PLISTBUDDY) -c "Set :com.apple.application-identifier 74WXJSBRUQ.$(PRODUCT_ID)" $(PRODUCT_ENT)
	cp $(PRODUCT_PROFILE) $(PRODUCT_APPEX)/Contents/embedded.provisionprofile
	codesign --force --options runtime $(TIMESTAMP) --entitlements $(PRODUCT_ENT) --sign "$(IDENTITY)" $(PRODUCT_APPEX)
	codesign --verify --strict --verbose=2 $(PRODUCT_APPEX)

# The module needs the macOS 27 SDK to build. A Mac without it signs a module
# built elsewhere (make product IDENTITY=- there), placed at $(PRODUCT_APPEX).
product-sign: $(ENTITLEMENTS)
	test -d $(PRODUCT_APPEX)
	cp $(ENTITLEMENTS) $(PRODUCT_ENT)
	$(PLISTBUDDY) -c "Set :com.apple.application-identifier 74WXJSBRUQ.$(PRODUCT_ID)" $(PRODUCT_ENT)
	codesign --force --options runtime $(TIMESTAMP) --entitlements $(PRODUCT_ENT) --sign "$(IDENTITY)" $(PRODUCT_APPEX)
	codesign --verify --strict --verbose=2 $(PRODUCT_APPEX)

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
