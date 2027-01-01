include $(TOPDIR)/rules.mk

PKG_NAME:=opendtv-it9175
PKG_VERSION:=2026.11.21
PKG_RELEASE:=2
PKG_LICENSE:=MIT
PKG_LICENSE_FILES:=LICENSE

PKG_SOURCE_PROTO:=git
PKG_SOURCE_URL:=https://github.com/TomBPotochek/stick-tv-player.git
PKG_SOURCE_DATE:=2026-11-21
PKG_SOURCE_VERSION:=0f93e6c5f9acc0bc15535cdd82b0cfcccb7292f3
PKG_SOURCE_SUBDIR:=$(PKG_NAME)-$(PKG_VERSION)
PKG_SOURCE:=$(PKG_NAME)-$(PKG_VERSION).tar.gz
PKG_MIRROR_HASH:=skip

PKG_BUILD_DIR:=$(BUILD_DIR)/$(PKG_NAME)-$(PKG_VERSION)
PKG_BUILD_DEPENDS:=rust/host

include $(INCLUDE_DIR)/package.mk
include $(INCLUDE_DIR)/rust-package.mk

# Build locked Rust dependencies online; PKG_SKIP_DOWNLOAD also controls
# whether OpenWrt fetches the package source archive.
CARGO_PKG_ARGS:=--locked

define Build/Prepare
	$(call Build/Prepare/Default)
	test -f $(PKG_BUILD_DIR)/crates/tuner/src/bin/stick-cli.rs
endef

define Package/opendtv-it9175
  SECTION:=utils
  CATEGORY:=Utilities
  TITLE:=IT9175 ISDB-T USB tuner diagnostic tools
  URL:=https://github.com/TomBPotochek/stick-tv-player
endef

define Package/opendtv-it9175/description
 Linux userspace driver and diagnostic CLI for MyGica/PT275 and GMA Now
 IT9175 ISDB-T USB tuner dongles.
endef

define Build/Compile
	$(call Build/Compile/Cargo/Default,crates/tuner,--bin stick-cli,build)
endef

define Package/opendtv-it9175/install
	$(INSTALL_DIR) $(1)/usr/bin
	$(INSTALL_BIN) $(PKG_BUILD_DIR)/target/$(RUSTC_TARGET_ARCH)/release/stick-cli $(1)/usr/bin/
	$(INSTALL_DIR) $(1)/usr/share/licenses/opendtv-it9175
	$(INSTALL_DATA) $(PKG_BUILD_DIR)/LICENSE $(1)/usr/share/licenses/opendtv-it9175/
endef

$(eval $(call BuildPackage,opendtv-it9175))
