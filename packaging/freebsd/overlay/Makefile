# Adapted from net-mgmt/netdata in freebsd/freebsd-ports at
# 55f1a4e580a762f9c68eaa6fd6ad8dccf708e9a5 for offline Poudriere builds.
PORTNAME=	netdata
.include "release.mk"

CATEGORIES=	net-mgmt
# The host supplies all four verified distfiles, including the Go vendor trees.
DISTFILES=	${DISTNAME}${EXTRACT_SUFX} \
		sqlite-src-${SQLITE_VERSION_NUMBER}.zip \
		agent_${NETDATA_DASHBOARD_VERSION}.tar.gz \
		netdata-go-vendor-${DISTVERSION}.tar.gz
DIST_SUBDIR=	${PORTNAME}

MAINTAINER=	local-build@example.invalid
COMMENT=	Real-time system and application monitoring
WWW=		https://github.com/netdata/netdata

LICENSE=			GPLv3 NCUL1
LICENSE_COMB=			multi
LICENSE_FILE_GPLv3=		${WRKSRC}/LICENSE
LICENSE_NAME_NCUL1=		Netdata Cloud UI License v1.0
LICENSE_FILE_NCUL1=		${WRKDIR}/dist/agent/v3/LICENSE.md
LICENSE_PERMS_NCUL1=		dist-mirror pkg-mirror auto-accept
LICENSE_DISTFILES_NCUL1=	agent_${NETDATA_DASHBOARD_VERSION}.tar.gz

LIB_DEPENDS+=	libabsl_base.so:devel/abseil \
		libbrotlicommon.so:archivers/brotli \
		libcurl.so:ftp/curl \
		libjson-c.so:devel/json-c \
		liblz4.so:archivers/liblz4 \
		libpcre2-8.so:devel/pcre2 \
		libprotobuf.so:devel/protobuf \
		libuuid.so:misc/libuuid \
		libuv.so:devel/libuv \
		libyaml.so:textproc/libyaml \
		libzstd.so:archivers/zstd
RUN_DEPENDS=	bash:shells/bash

USES=		cmake compiler:c++17-lang cpe localbase:ldflags pathfix \
		pkgconfig:both shebangfix ssl go:1.27+,no_targets,modules

USE_RC_SUBR=	${PORTNAME}
SHEBANG_GLOB=	*

# CMake invokes the ports Go toolchain directly.
CONFIGURE_ENV+=	${GO_ENV} GOROOT=${LOCALBASE}/go${GO_SUFFIX} GOTOOLCHAIN=local
MAKE_ENV+=	${GO_ENV} GOROOT=${LOCALBASE}/go${GO_SUFFIX} GOTOOLCHAIN=local \
		GOPROXY=off GOMAXPROCS=${MAKE_JOBS_NUMBER}

CMAKE_ARGS+=	-DWEB_DIR=share/netdata/web \
		-DNETDATA_SQLITE_SOURCE_DIR=${WRKDIR}/sqlite-src-${SQLITE_VERSION_NUMBER} \
		-DDASHBOARD_URL=file://${DISTDIR}/${DIST_SUBDIR}/agent_${NETDATA_DASHBOARD_VERSION}.tar.gz
CMAKE_ON=	ENABLE_DASHBOARD ENABLE_PLUGIN_GO ENABLE_PLUGIN_SCRIPTS ENABLE_ML
CMAKE_OFF=	DISABLE_HARDENING USE_LTO ENABLE_PLUGIN_CUPS ENABLE_PLUGIN_FREEIPMI \
		ENABLE_EXPORTER_PROMETHEUS_REMOTE_WRITE \
		ENABLE_PLUGIN_PYTHON ENABLE_NETDATA_JOURNAL_FILE_READER ENABLE_PLUGIN_CGROUP_NETWORK \
		ENABLE_PLUGIN_DEBUGFS ENABLE_PLUGIN_EBPF ENABLE_PLUGIN_IBM \
		ENABLE_PLUGIN_LOCAL_LISTENERS ENABLE_PLUGIN_NETFLOW \
		ENABLE_PLUGIN_NETWORK_VIEWER ENABLE_PLUGIN_NFACCT \
		ENABLE_PLUGIN_OTEL ENABLE_PLUGIN_PERF ENABLE_PLUGIN_SLABINFO \
		ENABLE_PLUGIN_SYSTEMD_JOURNAL ENABLE_PLUGIN_XENSTAT

CFLAGS+=	-D_WANT_VMMETER

EXTRACT_AFTER_ARGS=	--no-same-owner --no-same-permissions

SUB_FILES=	${PORTNAME}.conf.sample netdata-upgrade.ucl pkg-upgrade
SUB_LIST=	NETDATA_PERST=${NETDATA_PERST}

USERS=		netdata
GROUPS=		netdata

NETDATA_CACHE=	/var/cache/${PORTNAME}
NETDATA_LOG=	/var/log/${PORTNAME}
NETDATA_PERST=	/var/db/${PORTNAME}
NETDATA_RUN=	/var/run/${PORTNAME}

# Upstream only publishes a rolling, unversioned agent.tar.gz
NETDATA_DASHBOARD_VERSION=	20260115

PLIST_SUB=	NETDATA_CACHE=${NETDATA_CACHE} \
		NETDATA_LOG=${NETDATA_LOG} \
		NETDATA_PERST=${NETDATA_PERST} \
		NETDATA_RUN=${NETDATA_RUN}

post-install:
	${MKDIR} ${STAGEDIR}${ETCDIR}/scripts.d \
		 ${STAGEDIR}${PREFIX}/etc/newsyslog.conf.d \
		 ${STAGEDIR}${PREFIX}/share/pkg/triggers/post_install \
		 ${STAGEDIR}${NETDATA_CACHE} \
		 ${STAGEDIR}${NETDATA_LOG} \
		 ${STAGEDIR}${NETDATA_PERST} \
		 ${STAGEDIR}${NETDATA_PERST}/cloud.d \
		 ${STAGEDIR}${NETDATA_PERST}/registry \
		 ${STAGEDIR}${NETDATA_RUN}
	${ECHO_CMD} "INSTALL_TYPE='binpkg-freebsd'" > ${STAGEDIR}${ETCDIR}/.install-type
	${INSTALL_DATA} ${WRKDIR}/netdata.conf.sample ${STAGEDIR}${ETCDIR}/netdata.conf.sample
	${INSTALL_DATA} ${FILESDIR}/netdata.newsyslog.conf.sample ${STAGEDIR}${ETCDIR}/netdata.newsyslog.conf.sample
	${INSTALL_SCRIPT} ${FILESDIR}/netdata_required.sample ${STAGEDIR}${PREFIX}/etc/rc.d
	${INSTALL_SCRIPT} ${WRKDIR}/pkg-upgrade ${STAGEDIR}${PREFIX}/libexec/${PORTNAME}/
	${INSTALL_DATA} ${WRKDIR}/netdata-upgrade.ucl ${STAGEDIR}${PREFIX}/share/pkg/triggers/post_install/netdata.ucl
	${TOUCH} ${STAGEDIR}${ETCDIR}/.opt-out-from-anonymous-statistics
	${RM} -r ${STAGEDIR}${PREFIX}/libexec/${PORTNAME}/netdata-updater.sh \
		 ${STAGEDIR}${PREFIX}/lib/${PORTNAME}/conf.d/netdata-updater.conf \
		 ${STAGEDIR}${PREFIX}/lib/${PORTNAME}/system \
		 ${STAGEDIR}${PREFIX}/var
	${FIND} ${STAGEDIR}${PREFIX}/lib/${PORTNAME} -type f -name "*.conf" -exec ${MV} {} {}.sample \;

	# Collector profiles, alerts and hashed web assets vary by release.
	@cd ${STAGEDIR}${PREFIX} && ${FIND} -s lib/netdata/conf.d/go.d lib/netdata/conf.d/health.d \
		-type f > ${WRKDIR}/stock-plist
	@${SED} -e '/\.conf\.sample$$/s|^|@sample(netdata,netdata,0640) |' \
		${WRKDIR}/stock-plist >> ${TMPPLIST}
	@cd ${STAGEDIR}${PREFIX} && ${FIND} -s share/netdata/web -type f \
		! -name 'netdata-swagger.*' >> ${TMPPLIST}

.include <bsd.port.mk>
