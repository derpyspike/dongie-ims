# SPDX-License-Identifier: GPL-3.0-only
#
# OpenWrt package for dongie-ims, VoWiFi only.
#
# dongie-ims links patched copies of ims-go and wwan-go, so it cannot be built
# from the module cache: scripts/vendor.sh vendors the modules and applies
# patches/*.patch.  The build below drives "go" directly instead of the
# GOPATH-layout build in golang-package.mk, because that expects an unpatched,
# non-vendored module.

include $(TOPDIR)/rules.mk

PKG_NAME:=dongie-ims
PKG_VERSION:=0.5.2
PKG_RELEASE:=1

PKG_SOURCE_PROTO:=git
PKG_SOURCE_URL:=https://github.com/derpyspike/dongie-ims.git
PKG_SOURCE_VERSION:=v$(PKG_VERSION)
PKG_MIRROR_HASH:=skip

PKG_LICENSE:=GPL-3.0-only
PKG_LICENSE_FILES:=LICENSE
PKG_MAINTAINER:=akbar-npj

PKG_BUILD_DEPENDS:=golang/host
PKG_BUILD_PARALLEL:=1
PKG_BUILD_FLAGS:=no-mips16

GO_PKG:=dongie-ims

include $(INCLUDE_DIR)/package.mk
include ../../lang/golang/golang-package.mk

# Vendor + patch, then build from the vendored tree.
define Build/Configure
	:
endef

define Build/Compile
	# ims-go and wwan-go require go 1.26.3; upstream go.mod asks for a newer
	# patch release than many trees ship, so pin the directive to that floor.
	# Drop this once a release ships a go.mod that matches the tree's toolchain.
	cd $(PKG_BUILD_DIR) && \
		sed -i -e 's/^go 1\.[0-9][0-9.]*$$/go 1.26.3/' go.mod && \
		$(GO_BIN_PATH) GOTOOLCHAIN=local GOENV=off GOMODCACHE=$(GO_MOD_CACHE_DIR) \
		sh scripts/vendor.sh
	cd $(PKG_BUILD_DIR) && \
		$(GO_BIN_PATH) GOTOOLCHAIN=local GOENV=off GOMODCACHE=$(GO_MOD_CACHE_DIR) \
		CGO_ENABLED=0 GOOS=$(GO_OS) GOARCH=$(GO_ARCH) GOARM=$(GO_ARM) \
		go build -mod=vendor -trimpath -ldflags='-s -w' -o dongie-ims .
endef

define Package/dongie-ims
  SECTION:=net
  CATEGORY:=Network
  SUBMENU:=Telephony
  TITLE:=Userspace IMS/VoWiFi daemon for MSM8916 sticks
  URL:=https://github.com/derpyspike/dongie-ims
  DEPENDS:=+modemmanager
  USERID:=dongie:dongie
endef

define Package/dongie-ims/description
  Keeps the SIM registered with the carrier's IMS core over VoWiFi
  (IKEv2/SWu to the ePDG, EAP-AKA through ModemManager's qmi-proxy). The
  tunnel runs in userspace, so no interface, route or modem profile is
  touched. VoWiFi only: the VoLTE path is not enabled by this package.
endef

define Package/dongie-ims/conffiles
/etc/config/dongie-ims
endef

define Package/dongie-ims/install
	$(INSTALL_DIR) $(1)/usr/bin
	$(INSTALL_BIN) $(PKG_BUILD_DIR)/dongie-ims $(1)/usr/bin/dongie-ims

	$(INSTALL_DIR) $(1)/etc/config
	$(INSTALL_CONF) $(CURDIR)/files/dongie-ims.config $(1)/etc/config/dongie-ims
	$(INSTALL_DIR) $(1)/etc/init.d
	$(INSTALL_BIN) $(CURDIR)/files/dongie-ims.init $(1)/etc/init.d/dongie-ims
	$(INSTALL_DIR) $(1)/etc/dongie-ims
	$(INSTALL_DATA) $(CURDIR)/files/mode $(1)/etc/dongie-ims/mode
endef

$(eval $(call BuildPackage,dongie-ims))
