include $(TOPDIR)/rules.mk

PKG_NAME:=opendtv-server
PKG_VERSION:=0.1.0
PKG_RELEASE:=1
PKG_LICENSE:=MIT
PKG_LICENSE_FILES:=LICENSE
PKG_BUILD_DIR:=$(BUILD_DIR)/$(PKG_NAME)-$(PKG_VERSION)
PKG_BUILD_DEPENDS:=golang/host

GO_PKG:=github.com/agm2354/opendtv-server
GO_PKG_BUILD_PKG:=$(GO_PKG)
GO_PKG_INSTALL_BIN_PATH:=/usr/sbin

include $(INCLUDE_DIR)/package.mk
include $(TOPDIR)/feeds/packages/lang/golang/golang-package.mk

define Package/opendtv-server
  SECTION:=net
  CATEGORY:=Network
  TITLE:=OpenDTV ISDB-T streaming server
  DEPENDS:=+opendtv-it9175
endef

define Package/opendtv-server/description
 LAN TV streaming service for IT9175 USB tuners, with M3U, XMLTV, channel
 scanning, and recurring weekly or monthly scans.
endef

define Build/Prepare
	mkdir -p $(PKG_BUILD_DIR)
	$(CP) $(CURDIR)/src/. $(PKG_BUILD_DIR)/
	$(CP) $(realpath $(CURDIR))/../LICENSE $(PKG_BUILD_DIR)/LICENSE
endef

define Package/opendtv-server/install
	$(call GoPackage/Package/Install/Bin,$(1))
	$(INSTALL_DIR) $(1)/etc/init.d
	$(INSTALL_BIN) $(CURDIR)/files/opendtv-server.init $(1)/etc/init.d/opendtv-server
	$(INSTALL_DIR) $(1)/usr/share/licenses/opendtv-server
	$(INSTALL_DATA) $(PKG_BUILD_DIR)/LICENSE $(1)/usr/share/licenses/opendtv-server/
endef

$(eval $(call BuildPackage,opendtv-server))
