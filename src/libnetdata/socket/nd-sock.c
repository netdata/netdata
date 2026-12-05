// SPDX-License-Identifier: GPL-3.0-or-later

#include "libnetdata/libnetdata.h"

ENUM_STR_MAP_DEFINE(ND_SOCK_ERROR) = {
    { .id = ND_SOCK_ERR_NONE,                               .name = "no socket error", },
    { .id = ND_SOCK_ERR_CONNECTION_REFUSED,                 .name = "connection refused", },
    { .id = ND_SOCK_ERR_CANNOT_RESOLVE_HOSTNAME,            .name = "cannot resolve hostname", },
    { .id = ND_SOCK_ERR_FAILED_TO_CREATE_SOCKET,            .name = "cannot create socket", },
    { .id = ND_SOCK_ERR_NO_HOST_IN_DEFINITION,              .name = "no host in definition", },
    { .id = ND_SOCK_ERR_POLL_ERROR,                         .name = "socket poll() error", },
    { .id = ND_SOCK_ERR_TIMEOUT,                            .name = "timeout", },
    { .id = ND_SOCK_ERR_SSL_CANT_ESTABLISH_SSL_CONNECTION,  .name = "cannot establish SSL connection", },
    { .id = ND_SOCK_ERR_SSL_INVALID_CERTIFICATE,            .name = "invalid SSL certification", },
    { .id = ND_SOCK_ERR_SSL_FAILED_TO_OPEN,                 .name = "failed to open SSL", },
    { .id = ND_SOCK_ERR_THREAD_CANCELLED,                  .name = "thread cancelled", },
    { .id = ND_SOCK_ERR_NO_DESTINATION_AVAILABLE,          .name = "no destination available", },
    { .id = ND_SOCK_ERR_UNKNOWN_ERROR,                     .name = "unknown error", },

    // terminator
    { .name = NULL, .id = 0 }
};

ENUM_STR_DEFINE_FUNCTIONS(ND_SOCK_ERROR, ND_SOCK_ERR_NONE, "");

// --------------------------------------------------------------------------------------------------------------------

static const unsigned char alpn_proto_list[] = {
    18, 'n', 'e', 't', 'd', 'a', 't', 'a', '_', 's', 't', 'r', 'e', 'a', 'm', '/', '2', '.', '0',
    8, 'h', 't', 't', 'p', '/', '1', '.', '1'
};

static bool nd_sock_open_ssl(ND_SOCK *s) {
    if(!s) return false;

    if (netdata_ssl_open_ext(&s->ssl, s->ctx, s->fd, alpn_proto_list, sizeof(alpn_proto_list))) {
        // Set SNI hostname if available
        if(s->sni_hostname && *s->sni_hostname) {
            if(!SSL_set_tlsext_host_name(s->ssl.conn, s->sni_hostname)) {
                nd_log(NDLS_DAEMON, NDLP_WARNING,
                       "Failed to set SNI hostname '%s' for SSL connection",
                       s->sni_hostname);
                // Continue anyway - SNI failure is not fatal
            }

            // security_test_certificate() below only checks that a trusted CA signed the
            // certificate, so without this any trusted certificate - issued for any name -
            // would be accepted. An IP literal must match an iPAddress SAN, anything else a
            // dNSName, the same way the ACLK clients verify the cloud.
            if(s->verify_certificate) {
                // an IPv6 scope id (%iface) selects a local interface, it is not part of the
                // certificate name
                CLEAN_CHAR_P *expected = strdupz(s->sni_hostname);
                char *scope = strchr(expected, '%');
                if(scope)
                    *scope = '\0';

                X509_VERIFY_PARAM *param = SSL_get0_param(s->ssl.conn);

                // an empty name clears the expected hosts (disabling the check) and a name
                // starting with a dot matches every sub-domain of it
                if(!*expected || *expected == '.' ||
                   (!X509_VERIFY_PARAM_set1_ip_asc(param, expected) &&
                    !X509_VERIFY_PARAM_set1_host(param, expected, 0))) {
                    nd_log(NDLS_DAEMON, NDLP_ERR,
                           "Failed to set '%s' as the expected host of the SSL certificate",
                           s->sni_hostname);
                    s->error = ND_SOCK_ERR_SSL_FAILED_TO_OPEN;
                    return false;
                }
            }
        }

        if(!netdata_ssl_connect(&s->ssl)) {
            // couldn't connect
            s->error = ND_SOCK_ERR_SSL_CANT_ESTABLISH_SSL_CONNECTION;
            return false;
        }

        if (s->verify_certificate && security_test_certificate(s->ssl.conn)) {
            // certificate is not valid
            s->error = ND_SOCK_ERR_SSL_INVALID_CERTIFICATE;
            return false;
        }

        return true;
    }

    s->error = ND_SOCK_ERR_SSL_FAILED_TO_OPEN;
    return false;
}

bool nd_sock_connect_to_this(ND_SOCK *s, const char *definition, int default_port, time_t timeout, bool ssl) {
    if(!s)
        return false;

    nd_sock_close(s);

    if(!definition || !*definition) {
        s->error = ND_SOCK_ERR_NO_HOST_IN_DEFINITION;
        return false;
    }

    // Extract hostname for SNI before establishing connection
    // (unix domain sockets have no hostname to send or to verify)
    if(ssl && strncmp(definition, "unix:", 5) != 0 && *definition != '/') {
        CLEAN_CHAR_P *buffer = strdupz(definition);
        
        char *host = buffer;
        
        // Skip protocol prefix if present
        if(strncmp(host, "tcp:", 4) == 0)
            host += 4;
        else if(strncmp(host, "udp:", 4) == 0)
            host += 4;
        
        // Handle IPv6 addresses in brackets
        char *hostname_end = host;
        if(*host == '[') {
            host++;  // Skip opening bracket
            while(*hostname_end && *hostname_end != ']') hostname_end++;
            if(*hostname_end == ']')
                *hostname_end = '\0';
        }
        else {
            // For IPv4 or hostnames, find the end (before port or interface)
            while(*hostname_end && *hostname_end != ':' && *hostname_end != '%') hostname_end++;
            if(*hostname_end)
                *hostname_end = '\0';
        }
        
        // Store the hostname for SNI if it's not empty
        if(host && *host) {
            // RFC 6066 wants the SNI HostName without the DNS root dot, and OpenSSL compares
            // the expected certificate name literally
            size_t len = strlen(host);
            if(len > 1 && host[len - 1] == '.')
                host[len - 1] = '\0';

            s->sni_hostname = strdupz(host);
        }
    }

    struct timeval tv = {
        .tv_sec = timeout,
        .tv_usec = 0
    };

    s->fd = connect_to_this(definition, default_port, &tv);
    if(s->fd < 0) {
        s->error = -s->fd;
        s->fd = -1;
        return false;
    }

    if(ssl && s->ctx) {
        if (!nd_sock_open_ssl(s)) {
            netdata_ssl_close(&s->ssl);
            close(s->fd);
            s->fd = -1;
            freez(s->sni_hostname);
            s->sni_hostname = NULL;
            return false;
        }
    }
    else
        s->ssl = NETDATA_SSL_UNSET_CONNECTION;

    return true;
}

ALWAYS_INLINE
ssize_t nd_sock_send_timeout(ND_SOCK *s, void *buf, size_t len, int flags, time_t timeout) {
    switch(wait_on_socket_or_cancel_with_timeout(&s->ssl, s->fd, (int)(timeout * 1000), POLLOUT, NULL)) {
        case 0: // data are waiting
            break;

        case 1: // timeout
            s->error = ND_SOCK_ERR_TIMEOUT;
            return 0;

        case -1: // thread cancelled
            s->error = ND_SOCK_ERR_THREAD_CANCELLED;
            return -1;

        case 2:  // poll() error
            s->error = ND_SOCK_ERR_POLL_ERROR;
            return -1;

        default:
            s->error = ND_SOCK_ERR_UNKNOWN_ERROR;
            return -1;
    }

    if(s->ssl.conn) {
        if (nd_sock_is_ssl(s))
            return netdata_ssl_write(&s->ssl, buf, len);
        else
            return -1;
    }

    return send(s->fd, buf, len, flags);
}

ALWAYS_INLINE
ssize_t nd_sock_recv_timeout(ND_SOCK *s, void *buf, size_t len, int flags, time_t timeout) {
    switch(wait_on_socket_or_cancel_with_timeout(&s->ssl, s->fd, (int)(timeout * 1000), POLLIN, NULL)) {
        case 0: // data are waiting
            break;

        case 1: // timeout
            s->error = ND_SOCK_ERR_TIMEOUT;
            return 0;

        case -1: // thread cancelled
            s->error = ND_SOCK_ERR_THREAD_CANCELLED;
            return -1;

        case 2:  // poll() error
            s->error = ND_SOCK_ERR_POLL_ERROR;
            return -1;

        default:
            s->error = ND_SOCK_ERR_UNKNOWN_ERROR;
            return -1;
    }

    if (nd_sock_is_ssl(s))
        return netdata_ssl_read(&s->ssl, buf, len);

    return recv(s->fd, buf, len, flags);
}
