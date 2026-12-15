// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"

// "AD FS" keeps its counters at object scope; every chart is a row here, updated in this order.
static struct perflib_chart adfs_charts[] = {
    {
        .id = "ad_login_connection_failures",
        .family = "ad",
        .context = "adfs.ad_login_connection_failures",
        .title = "Connection failures",
        .units = "failures/s",
        .priority = PRIO_ADFS_LOGIN_CONNECTION_FAILURES_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("AD Login Connection Failures", "connection", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "certificate_authentications",
        .family = "ad",
        .context = "adfs.certificate_authentications",
        .title = "User Certificate authentications",
        .units = "authentications/s",
        .priority = PRIO_ADFS_CERTIFICATE_AUTHENTICATION_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Certificate Authentications", "authentications", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "db_artifact_failures",
        .family = "db artifact",
        .context = "adfs.db_artifact_failures",
        .title = "Connection failures to the artifact database",
        .units = "failures/s",
        .priority = PRIO_ADFS_DB_ARTIFACT_FAILURE_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Artifact Database Connection Failures", "connection", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "db_artifact_query_time_seconds",
        .family = "db artifact",
        .context = "adfs.db_artifact_query_time_seconds",
        .title = "Time taken for an artifact database query",
        .units = "seconds/s",
        .priority = PRIO_ADFS_DB_ARTIFACT_QUERY_TIME_SECONDS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Average Artifact Database Query Time", "query_time", 1, 1000, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "db_config_failures",
        .family = "db config",
        .context = "adfs.db_config_failures",
        .title = "Connection failures to the configuration database",
        .units = "failures/s",
        .priority = PRIO_ADFS_DB_CONFIG_FAILURE_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Configuration Database Connection Failures", "connection", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "db_config_query_time_seconds",
        .family = "db config",
        .context = "adfs.db_config_query_time_seconds",
        .title = "Time taken for a configuration database query",
        .units = "seconds/s",
        .priority = PRIO_ADFS_DB_CONFIG_QUERY_TIME_SECONDS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Average Config Database Query Time", "query_time", 1, 1000, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "device_authentications",
        .family = "auth",
        .context = "adfs.device_authentications",
        .title = "Device authentications",
        .units = "authentications/s",
        .priority = PRIO_ADFS_DEVICE_AUTHENTICATIONS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Device Authentications", "authentications", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "extranet_account_lockouts",
        .family = "auth",
        .context = "adfs.extranet_account_lockouts",
        .title = "Extranet account lockouts",
        .units = "lockouts/s",
        .priority = PRIO_ADFS_EXTRANET_ACCOUNT_LOCKOUTS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Extranet Account Lockouts", "lockouts", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "external_authentications",
        .family = "auth",
        .context = "adfs.external_authentications",
        .title = "Authentications from external MFA providers",
        .units = "authentications/s",
        .priority = PRIO_ADFS_EXTERNAL_AUTHENTICATION_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("External Authentications", "success", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("External Authentication Failures", "failure", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "federated_authentications",
        .family = "auth",
        .context = "adfs.federated_authentications",
        .title = "Authentications from Federated Sources",
        .units = "authentications/s",
        .priority = PRIO_ADFS_FEDERATION_AUTHENTICATION_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Federated Authentications", "authentications", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "federation_metadata_requests",
        .family = "auth",
        .context = "adfs.federation_metadata_requests",
        .title = "Federation Metadata requests",
        .units = "requests/s",
        .priority = PRIO_ADFS_FEDERATION_REQUESTS_AUTHENTICATION_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Federation Metadata Requests", "requests", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "oauth_authorization_requests",
        .family = "oauth",
        .context = "adfs.oauth_authorization_requests",
        .title = "Incoming requests to the OAuth Authorization endpoint",
        .units = "requests/s",
        .priority = PRIO_ADFS_OAUTH_AUTHORIZED_REQUEST,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("OAuth AuthZ Requests", "requests", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "oauth_client_authentications",
        .family = "oauth",
        .context = "adfs.oauth_client_authentications",
        .title = "OAuth client authentications",
        .units = "authentications/s",
        .priority = PRIO_ADFS_OAUTH_CLIENT_AUTHORIZATION_REQUEST,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("OAuth Client Authentications", "success", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("OAuth Client Authentications Failures", "failure", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "oauth_client_credentials_requests",
        .family = "oauth",
        .context = "adfs.oauth_client_credentials_requests",
        .title = "OAuth client credentials requests",
        .units = "requests/s",
        .priority = PRIO_ADFS_OAUTH_CLIENT_CREDENTIAL_REQUEST,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("OAuth Client Credentials Requests", "success", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("OAuth Client Credentials Request Failures", "failure", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "oauth_client_privkey_jwt_authentications",
        .family = "oauth",
        .context = "adfs.oauth_client_privkey_jwt_authentications",
        .title = "OAuth client private key JWT authentications",
        .units = "authentications/s",
        .priority = PRIO_ADFS_OAUTH_CLIENT_PRV_KEY_JWT_AUTH,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("OAuth Client Private Key Jwt Authentications", "success", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("OAuth Client Private Key Jwt Authentication Failures", "failure", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "oauth_client_secret_basic_authentications",
        .family = "oauth",
        .context = "adfs.oauth_client_secret_basic_authentications",
        .title = "OAuth client secret basic authentications",
        .units = "authentications/s",
        .priority = PRIO_ADFS_OAUTH_CLIENT_SECRET_BASIC_AUTH,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("OAuth Client Secret Basic Authentications", "success", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("OAuth Client Secret Basic Authentication Failures", "failure", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "oauth_client_secret_post_authentications",
        .family = "oauth",
        .context = "adfs.oauth_client_secret_post_authentications",
        .title = "OAuth client secret post authentications",
        .units = "authentications/s",
        .priority = PRIO_ADFS_OAUTH_CLIENT_SECRET_POST_AUTH,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("OAuth Client Secret Post Authentications", "success", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("OAuth Client Secret Post Authentication Failures", "failure", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "oauth_client_windows_authentications",
        .family = "oauth",
        .context = "adfs.oauth_client_windows_authentications",
        .title = "OAuth client windows integrated authentications",
        .units = "authentications/s",
        .priority = PRIO_ADFS_OAUTH_CLIENT_WINDOWS_AUTH,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("OAuth Client Windows Integrated Authentications", "success", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("OAuth Client Windows Integrated Authentication Failures", "failure", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "oauth_logon_certificate_requests",
        .family = "oauth",
        .context = "adfs.oauth_logon_certificate_requests",
        .title = "OAuth logon certificate requests",
        .units = "requests/s",
        .priority = PRIO_ADFS_OAUTH_CLIENT_LOGON_CERTIFICATE_REQUEST,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("OAuth Logon Certificate Token Requests", "success", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("OAuth Logon Certificate Request Failures", "failure", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "oauth_password_grant_requests",
        .family = "oauth",
        .context = "adfs.oauth_password_grant_requests",
        .title = "OAuth password grant requests",
        .units = "authentications/s",
        .priority = PRIO_ADFS_OAUTH_PASSWORD_GRANT_REQUESTS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("OAuth Password Grant Requests", "success", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("OAuth Password Grant Request Failures", "failure", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "oauth_token_requests_success",
        .family = "oauth",
        .context = "adfs.oauth_token_requests",
        .title = "Successful RP token requests over OAuth protocol",
        .units = "requests/s",
        .priority = PRIO_ADFS_OAUTH_TOKEN_REQUESTS_SUCCESS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("OAuth Token Requests", "success", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "passive_requests",
        .family = "requests",
        .context = "adfs.passive_requests",
        .title = "Passive requests",
        .units = "requests/s",
        .priority = PRIO_ADFS_PASSIVE_REQUESTS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Passive Requests", "passive", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "passport_authentications",
        .family = "auth",
        .context = "adfs.passport_authentications",
        .title = "Microsoft Passport SSO authentications",
        .units = "authentications/s",
        .priority = PRIO_ADFS_PASSPORT_AUTHENTICATOR,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Microsoft Passport Authentications", "passport", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "password_change_requests",
        .family = "auth",
        .context = "adfs.password_change_requests",
        .title = "Password change requests",
        .units = "requests/s",
        .priority = PRIO_ADFS_PASSWORD_CHANGE_REQUEST,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Password Change Successful Requests", "success", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("Password Change Failed Requests", "failure", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "samlp_token_requests_success",
        .family = "requests",
        .context = "adfs.samlp_token_requests_success",
        .title = "Successful RP token requests over SAML-P protocol",
        .units = "requests/s",
        .priority = PRIO_ADFS_SAMLP_TOKEN_REQUESTS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("SAML-P Token Requests", "success", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "wstrust_token_requests_success",
        .family = "requests",
        .context = "adfs.wstrust_token_requests_success",
        .title = "Successful RP token requests over WS-Trust protocol",
        .units = "requests/s",
        .priority = PRIO_ADFS_WSTRUST_TOKEN_SUCCESS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("WS-Trust Token Requests", "success", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "sso_authentications",
        .family = "auth",
        .context = "adfs.sso_authentications",
        .title = "SSO authentications",
        .units = "authentications/s",
        .priority = PRIO_ADFS_SSO_AUTH,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("SSO Authentications", "success", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("SSO Authentication Failures", "failure", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "token_requests",
        .family = "requests",
        .context = "adfs.token_requests",
        .title = "Token access requests",
        .units = "requests/s",
        .priority = PRIO_ADFS_TOKEN_REQUEST,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Token Requests", "requests", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "userpassword_authentications",
        .family = "auth",
        .context = "adfs.userpassword_authentications",
        .title = "AD U/P authentications",
        .units = "authentications/s",
        .priority = PRIO_ADFS_USER_PASS_AUTH,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("U/P Authentications", "success", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("U/P Authentication Failures", "failure", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "windows_integrated_authentications",
        .family = "auth",
        .context = "adfs.windows_integrated_authentications",
        .title = "Windows integrated authentications using Kerberos or NTLM",
        .units = "authentications/s",
        .priority = PRIO_ADFS_TRUST_TOKEN_SUCCESS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Windows Integrated Authentications", "authentications", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "wsfed_token_requests_success",
        .family = "requests",
        .context = "adfs.wsfed_token_requests_success",
        .title = "Successful RP token requests over WS-Fed protocol",
        .units = "requests/s",
        .priority = PRIO_ADFS_WSFED_TOKEN_REQUESTS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("WS-Fed Token Requests", "success", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
};

static bool do_ADFS(PERF_DATA_BLOCK *pDataBlock, int update_every)
{
    PERF_OBJECT_TYPE *pObjectType = perflibFindObjectTypeByName(pDataBlock, "AD FS");
    if (!pObjectType)
        return false;

    perflib_charts_collect(
        adfs_charts,
        _countof(adfs_charts),
        "adfs",
        "PerflibADFS",
        pDataBlock,
        pObjectType,
        perflibGetObjectCounter,
        update_every);

    return true;
}

int do_PerflibADFS(int update_every, usec_t dt __maybe_unused)
{
    DWORD id = RegistryFindIDByName("AD FS");
    if (id == PERFLIB_REGISTRY_NAME_NOT_FOUND)
        return -1;

    PERF_DATA_BLOCK *pDataBlock = perflibGetPerformanceData(id);
    if (!pDataBlock)
        return 0;

    if (!do_ADFS(pDataBlock, update_every))
        return 0;

    return 0;
}
