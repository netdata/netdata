// SPDX-License-Identifier: GPL-3.0-or-later

#include "daemon/common.h"
#include "netdata-conf-ssl.h"

void netdata_conf_ssl(void) {
    FUNCTION_RUN_ONCE();

    netdata_ssl_initialize_openssl();
}
