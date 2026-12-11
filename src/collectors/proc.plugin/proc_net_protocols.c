// SPDX-License-Identifier: GPL-3.0-or-later

#include "proc_net_protocols.h"

typedef struct {
    dev_t device;
    ino_t inode;
    bool valid;
} MIB_ID;

typedef struct {
    MIB_ID id;
    usec_t time;
} MIB_READING;

typedef struct {
    char path[FILENAME_MAX + 1];
    procfile *dedicated;
    const procfile *chart;
    MIB_READING chart_reading;
} MIB_SOURCE;

typedef struct {
    uint64_t value[PROTOCOL_COLUMNS];
    uint16_t valid;
} COUNTERS;

typedef enum {
    FAMILY_UNKNOWN,
    FAMILY_IPV4,
    FAMILY_DUAL,
} FAMILY;

typedef struct {
    char namespace_id[sizeof(((PROTOCOL_SAMPLE *)0)->namespace_id)];
    MIB_READING ipv4, ipv6;
    FAMILY family;
    COUNTERS tcp, udp4, udp6;
} OBSERVATION;

static MIB_SOURCE snmp, snmp6;
static char netns_path[FILENAME_MAX + 1], ipv6_disable_path[FILENAME_MAX + 1], protocols_path[FILENAME_MAX + 1];
static OBSERVATION previous;

static const char *const mib_names[PROTOCOL_ROWS][PROTOCOL_COLUMNS] = {
    [PROTOCOL_TCP] = {
        [PROTOCOL_RECEIVED] = "InSegs",
        [PROTOCOL_SENT] = "OutSegs",
        [PROTOCOL_ERRORS] = "InErrs",
        [PROTOCOL_ACTIVE] = "ActiveOpens",
        [PROTOCOL_ESTABLISHED] = "CurrEstab",
        [PROTOCOL_PASSIVE] = "PassiveOpens",
        [PROTOCOL_RESET] = "EstabResets",
        [PROTOCOL_RETRANSMITTED] = "RetransSegs",
    },
    [PROTOCOL_UDP] = {
        [PROTOCOL_RECEIVED] = "InDatagrams",
        [PROTOCOL_SENT] = "OutDatagrams",
        [PROTOCOL_ERRORS] = "InErrors",
        [PROTOCOL_NO_PORT] = "NoPorts",
    },
};

static MIB_ID mib_identity_from_stat(const struct stat *st) {
    return (MIB_ID){ .device = st->st_dev, .inode = st->st_ino, .valid = true };
}

static MIB_ID mib_identity_from_fd(int fd) {
    struct stat st;
    return fstat(fd, &st) == 0 ? mib_identity_from_stat(&st) : (MIB_ID){0};
}

static bool mib_identity_equal(MIB_ID left, MIB_ID right) {
    return left.valid && right.valid && left.device == right.device && left.inode == right.inode;
}

static bool mib_path_matches(const MIB_SOURCE *source, MIB_ID id) {
    struct stat st;
    return stat(source->path, &st) == 0 && mib_identity_equal(mib_identity_from_stat(&st), id);
}

static procfile *read_chart_mib(procfile *ff, bool ipv6, usec_t (*now)(void)) {
    MIB_SOURCE *source = ipv6 ? &snmp6 : &snmp;
    // procfile can replace the descriptor while rewinding a nonseekable file.
    MIB_ID id = mib_identity_from_fd(ff->fd);
    ff = procfile_readall(ff);
    if (ff)
        source->chart_reading = (MIB_READING){ .id = id, .time = now() };
    source->chart = ff;
    return ff;
}

procfile *proc_net_protocols_read_chart_mib(procfile *ff, bool ipv6) {
    return read_chart_mib(ff, ipv6, now_monotonic_usec);
}

static void mib_close_dedicated(MIB_SOURCE *source) {
    procfile_close(source->dedicated);
    source->dedicated = NULL;
}

static const procfile *mib_read(MIB_SOURCE *source, MIB_READING *reading, bool *missing, usec_t (*now)(void)) {
    struct stat st;
    if (stat(source->path, &st) != 0) {
        if (missing)
            *missing = (errno == ENOENT);
        mib_close_dedicated(source);
        return NULL;
    }

    MIB_ID current = mib_identity_from_stat(&st);
    if (source->chart && mib_identity_equal(source->chart_reading.id, current)) {
        mib_close_dedicated(source);
        *reading = source->chart_reading;
        return source->chart;
    }

    if (source->dedicated && !mib_identity_equal(mib_identity_from_fd(source->dedicated->fd), current))
        mib_close_dedicated(source);

    if (!source->dedicated) {
        source->dedicated = procfile_open_no_log(source->path, " \t", PROCFILE_FLAG_DEFAULT);
        if (!source->dedicated)
            return NULL;
        if (!mib_identity_equal(mib_identity_from_fd(source->dedicated->fd), current)) {
            mib_close_dedicated(source);
            return NULL;
        }
    }

    source->dedicated = procfile_readall(source->dedicated);
    if (!source->dedicated)
        return NULL;

    *reading = (MIB_READING){ .id = current, .time = now() };
    return source->dedicated;
}

static bool parse_counter(const char *text, uint64_t *value) {
    if (!text || *text < '0' || *text > '9')
        return false;

    char *end;
    errno = 0;
    unsigned long long parsed = strtoull(text, &end, 10);
    if (*end || errno == ERANGE)
        return false;

    *value = parsed;
    return true;
}

static size_t line_words(const procfile *ff, size_t line) {
    size_t words = procfile_linewords(ff, line);
    // procfile records an empty last word when whitespace precedes the newline.
    return words && !*procfile_lineword(ff, line, words - 1) ? words - 1 : words;
}

static int mib_column(PROTOCOL_ROW row, const char *key) {
    for (int col = 0; col < PROTOCOL_COLUMNS; col++)
        if (mib_names[row][col] && strcmp(mib_names[row][col], key) == 0)
            return col;
    return -1;
}

static void add_counter(COUNTERS *counters, uint16_t *seen, int col, const char *text) {
    uint16_t bit = 1U << col;
    if (*seen & bit) {
        counters->valid &= ~bit;
        return;
    }
    *seen |= bit;

    uint64_t value;
    if (!parse_counter(text, &value))
        return;

    // The kernel emits the per-CPU sum as an unsigned long, including any negative result.
    if (col == PROTOCOL_ESTABLISHED && value > LONG_MAX)
        return;

    counters->valid |= bit;
    counters->value[col] = value;
}

static void parse_snmp_pair(const procfile *ff, size_t header, size_t values, PROTOCOL_ROW row, COUNTERS *counters) {
    size_t words = line_words(ff, header);
    if (words != line_words(ff, values))
        return;

    uint16_t seen = 0;
    for (size_t w = 1; w < words; w++) {
        int col = mib_column(row, procfile_lineword(ff, header, w));
        if (col >= 0)
            add_counter(counters, &seen, col, procfile_lineword(ff, values, w));
    }
}

static void parse_snmp(const procfile *ff, OBSERVATION *o) {
    size_t index[PROTOCOL_ROWS][2];
    size_t count[PROTOCOL_ROWS] = {0};

    for (size_t line = 0; line < procfile_lines(ff); line++) {
        const char *key = procfile_lineword(ff, line, 0);
        PROTOCOL_ROW row;
        // The chart reader separates on colons. Dedicated readers keep them in the key.
        if (strcmp(key, "Tcp") == 0 || strcmp(key, "Tcp:") == 0)
            row = PROTOCOL_TCP;
        else if (strcmp(key, "Udp") == 0 || strcmp(key, "Udp:") == 0)
            row = PROTOCOL_UDP;
        else
            continue;

        if (count[row] < 2)
            index[row][count[row]] = line;
        count[row]++;
    }

    if (count[PROTOCOL_TCP] == 2)
        parse_snmp_pair(ff, index[PROTOCOL_TCP][0], index[PROTOCOL_TCP][1], PROTOCOL_TCP, &o->tcp);
    if (count[PROTOCOL_UDP] == 2)
        parse_snmp_pair(ff, index[PROTOCOL_UDP][0], index[PROTOCOL_UDP][1], PROTOCOL_UDP, &o->udp4);
}

static bool parse_snmp6(const procfile *ff, COUNTERS *udp6) {
    bool observed_ip6 = false;
    uint16_t seen = 0;

    for (size_t line = 0; line < procfile_lines(ff); line++) {
        const char *key = procfile_lineword(ff, line, 0);
        size_t words = line_words(ff, line);
        const char *value = words == 2 ? procfile_lineword(ff, line, 1) : "";

        if (strncmp(key, "Udp6", 4) == 0) {
            int col = mib_column(PROTOCOL_UDP, key + 4);
            if (col >= 0)
                add_counter(udp6, &seen, col, value);
        } else if (strcmp(key, "Ip6InReceives") == 0) {
            uint64_t ignored;
            observed_ip6 |= parse_counter(value, &ignored);
        }
    }

    return observed_ip6 || udp6->valid;
}

// Linux registers TCPv6 and UDPv6 before allowing IPv6 sockets. A registered
// transport still counts when it has no open sockets.
static bool registry_is_ipv4_only(const procfile *ff) {
    // A registry spanning multiple reads can change between kernel iterations.
    if (ff->stats.max_read_size != ff->len || strcmp(procfile_lineword(ff, 0, 0), "protocol") ||
        strcmp(procfile_lineword(ff, 0, 1), "size"))
        return false;

    bool tcp = false, udp = false;
    for (size_t line = 1; line < procfile_lines(ff); line++) {
        if (!line_words(ff, line))
            continue;

        const char *name = procfile_lineword(ff, line, 0);
        uint64_t size;
        if (strendswith(name, "v6") || !parse_counter(procfile_lineword(ff, line, 1), &size))
            return false;

        tcp |= strcmp(name, "TCP") == 0;
        udp |= strcmp(name, "UDP") == 0;
    }
    return tcp && udp;
}

static bool ipv6_is_disabled(void) {
    char value[64];
    int rc = read_txt_file(ipv6_disable_path, value, sizeof(value));
    if (rc != 0) {
        // Only a missing parameter at open time can indicate an absent module.
        if (rc != 1 || errno != ENOENT)
            return false;

        procfile *ff = procfile_readall(procfile_open_no_log(protocols_path, " \t", PROCFILE_FLAG_DEFAULT));
        bool ipv4_only = ff && registry_is_ipv4_only(ff);
        procfile_close(ff);
        return ipv4_only;
    }

    const char *start = trim(value);
    if (!start)
        return false;

    char *end;
    errno = 0;
    long disabled = strtol(start, &end, 10);
    return !errno && !*end && disabled >= INT_MIN && disabled <= INT_MAX && disabled != 0;
}

static OBSERVATION observe(usec_t (*now)(void)) {
    OBSERVATION o = {0};
    const procfile *ff = mib_read(&snmp, &o.ipv4, NULL, now);
    if (!ff) {
        mib_close_dedicated(&snmp6);
        return o;
    }

    parse_snmp(ff, &o);

    bool missing = false;
    ff = mib_read(&snmp6, &o.ipv6, &missing, now);
    if (ff && parse_snmp6(ff, &o.udp6) && mib_path_matches(&snmp6, o.ipv6.id))
        o.family = FAMILY_DUAL;
    else if (missing && ipv6_is_disabled())
        o.family = FAMILY_IPV4;

    ssize_t len = readlink(netns_path, o.namespace_id, sizeof(o.namespace_id));
    if (len >= 0 && (size_t)len < sizeof(o.namespace_id))
        o.namespace_id[len] = '\0';
    else
        o.namespace_id[0] = '\0';

    // Confirm PID 1 still points at the IPv4 source after the IPv6 observation.
    if (!mib_path_matches(&snmp, o.ipv4.id))
        return (OBSERVATION){0};

    return o;
}

static double counter_delta(const COUNTERS *old, const COUNTERS *current, PROTOCOL_COLUMN col) {
    uint16_t bit = 1U << col;
    if (!(old->valid & current->valid & bit) || current->value[col] < old->value[col])
        return NAN;
    return (double)(current->value[col] - old->value[col]);
}

static double mib_elapsed_seconds(MIB_READING old, MIB_READING current) {
    if (!mib_identity_equal(old.id, current.id))
        return 0;

    return (double)clocks_usec_delta_or_zero(current.time, old.time) / USEC_PER_SEC;
}

static PROTOCOL_SAMPLE make_sample(const OBSERVATION *old, const OBSERVATION *current) {
    static const char *const families[] = {
        [FAMILY_UNKNOWN] = "Unknown",
        [FAMILY_IPV4] = "IPv4",
        [FAMILY_DUAL] = "IPv4+IPv6",
    };

    PROTOCOL_SAMPLE sample = {
        .available = current->tcp.valid ||
                     (current->family == FAMILY_IPV4 && current->udp4.valid) ||
                     (current->family == FAMILY_DUAL && (current->udp4.valid & current->udp6.valid)),
        .family = families[current->family],
    };
    memcpy(sample.namespace_id, current->namespace_id, sizeof(sample.namespace_id));
    for (size_t row = 0; row < PROTOCOL_ROWS; row++)
        for (size_t col = 0; col < PROTOCOL_COLUMNS; col++)
            sample.values[row][col] = NAN;

    if (current->tcp.valid & (1U << PROTOCOL_ESTABLISHED))
        sample.values[PROTOCOL_TCP][PROTOCOL_ESTABLISHED] = (double)current->tcp.value[PROTOCOL_ESTABLISHED];

    double elapsed4 = mib_elapsed_seconds(old->ipv4, current->ipv4);
    if (elapsed4 == 0 ||
        (old->namespace_id[0] && current->namespace_id[0] && strcmp(old->namespace_id, current->namespace_id) != 0))
        return sample;

    if ((old->family == FAMILY_IPV4) == (current->family == FAMILY_IPV4)) {
        for (int col = 0; col < PROTOCOL_COLUMNS; col++)
            if (col != PROTOCOL_ESTABLISHED)
                sample.values[PROTOCOL_TCP][col] = counter_delta(&old->tcp, &current->tcp, col) / elapsed4;

        double received = counter_delta(&old->tcp, &current->tcp, PROTOCOL_RECEIVED);
        double sent = counter_delta(&old->tcp, &current->tcp, PROTOCOL_SENT);
        sample.values[PROTOCOL_TCP][PROTOCOL_SEGMENTS] = (received + sent) / elapsed4;
    }

    if (current->family == FAMILY_IPV4 && old->family == FAMILY_IPV4) {
        for (int col = 0; col < PROTOCOL_COLUMNS; col++)
            sample.values[PROTOCOL_UDP][col] = counter_delta(&old->udp4, &current->udp4, col) / elapsed4;
    } else if (current->family == FAMILY_DUAL && old->family == FAMILY_DUAL) {
        double elapsed6 = mib_elapsed_seconds(old->ipv6, current->ipv6);
        if (elapsed6 == 0)
            return sample;

        // The families can be read at different points in each collection cycle.
        for (int col = 0; col < PROTOCOL_COLUMNS; col++) {
            double ipv4 = counter_delta(&old->udp4, &current->udp4, col) / elapsed4;
            double ipv6 = counter_delta(&old->udp6, &current->udp6, col) / elapsed6;
            sample.values[PROTOCOL_UDP][col] = ipv4 + ipv6;
        }
    }

    return sample;
}

static void set_source_paths(const char *host_prefix) {
    snprintfz(snmp.path, FILENAME_MAX, "%s/proc/1/net/snmp", host_prefix);
    snprintfz(snmp6.path, FILENAME_MAX, "%s/proc/1/net/snmp6", host_prefix);
    snprintfz(netns_path, FILENAME_MAX, "%s/proc/1/ns/net", host_prefix);
    snprintfz(protocols_path, FILENAME_MAX, "%s/proc/1/net/protocols", host_prefix);
    snprintfz(ipv6_disable_path, FILENAME_MAX, "%s/sys/module/ipv6/parameters/disable", host_prefix);
}

static PROTOCOL_SAMPLE collect_sample(usec_t (*now)(void)) {
    OBSERVATION current = observe(now);
    snmp.chart = snmp6.chart = NULL;

    PROTOCOL_SAMPLE sample = make_sample(&previous, &current);
    previous = current;
    return sample;
}

static void reset_sources(void) {
    mib_close_dedicated(&snmp);
    mib_close_dedicated(&snmp6);
    snmp.chart = snmp6.chart = NULL;
    previous = (OBSERVATION){0};
}

void proc_net_protocols_init(void) {
    set_source_paths(netdata_configured_host_prefix);
    proc_net_protocols_register();
}

void proc_net_protocols_sample(void) {
    PROTOCOL_SAMPLE sample = collect_sample(now_monotonic_usec);
    proc_net_protocols_publish(&sample);
}

void proc_net_protocols_cleanup(void) {
    proc_net_protocols_unregister();
    reset_sources();
}

static usec_t unittest_time;

static usec_t unittest_clock(void) {
    return unittest_time;
}

static PROTOCOL_SAMPLE unittest_next_sample(void) {
    unittest_time += 2 * USEC_PER_SEC;
    return collect_sample(unittest_clock);
}

static bool unittest_write(const char *path, const char *data) {
    FILE *file = fopen(path, "w");
    if (!file)
        return false;

    bool written = fputs(data, file) >= 0;
    return fclose(file) == 0 && written;
}

int proc_net_protocols_unittest(void) {
    static const char *const directories[] = {
        "/proc", "/proc/1", "/proc/1/net", "/proc/1/ns", "/proc/net",
        "/sys", "/sys/module", "/sys/module/ipv6", "/sys/module/ipv6/parameters",
    };
    static const char initial[] =
        "Tcp: OutSegs InSegs CurrEstab InErrs\nTcp: 30 20 4 3\n"
        "Udp: InDatagrams NoPorts OutDatagrams\nUdp: 50 0 70\n";
    static const char second[] =
        "Tcp: OutSegs InSegs CurrEstab InErrs  \nTcp: 39 24 6 5\n"
        "Udp: InDatagrams NoPorts OutDatagrams\nUdp: 52 2 72\n";
    static const char changed[] =
        "Tcp: OutSegs InSegs CurrEstab InErrs\nTcp: 49 1 7 6\n"
        "Udp: InDatagrams NoPorts OutDatagrams\nUdp: 62 3 82\n";
    static const char malformed[] =
        "Tcp: OutSegs InSegs CurrEstab InErrs InErrs\nTcp: 53 5 18446744073709551615 8 9\n"
        "Udp: InDatagrams NoPorts OutDatagrams\nUdp: 64 4 84\n";
    static const char initial6[] = "Ip6InReceives 18\nUdp6InDatagrams 3\nUdp6NoPorts 1\n";
    static const char second6[] = "Ip6InReceives 20\nUdp6InDatagrams 11\nUdp6NoPorts 4\n";
    static const char malformed6[] = "Ip6InReceives 22\nUdp6InDatagrams 13\nUdp6NoPorts 6x\nUdp6NoPorts 8\n";

    static const char protocols4[] = "protocol  size sockets\nUDP 1152 0\nTCP 2368 1\n";

    char root[] = "/tmp/netdata-protocols-XXXXXX";
    if (!mkdtemp(root))
        return 1;

    set_source_paths(root);
    char path[FILENAME_MAX + 1], chart_path[FILENAME_MAX + 1], previous_path[FILENAME_MAX + 1];
    char registry_path[FILENAME_MAX + 1];
    snprintfz(registry_path, FILENAME_MAX, "%s/proc/1/net/protocols", root);
    snprintfz(chart_path, FILENAME_MAX, "%s/proc/net/snmp", root);
    snprintfz(previous_path, FILENAME_MAX, "%s/proc/1/net/snmp.old", root);
    procfile *chart4 = NULL, *chart6 = NULL;
    size_t created = 0;
    int errors = 0;

#define CHECK_PROTOCOLS(condition) do { \
    if (!(condition)) { \
        fprintf(stderr, "proc_net_protocols_unittest line %d failed: %s\n", __LINE__, #condition); \
        errors++; \
        goto cleanup; \
    } \
} while (0)
#define TCP(column) sample.values[PROTOCOL_TCP][PROTOCOL_##column]
#define UDP(column) sample.values[PROTOCOL_UDP][PROTOCOL_##column]

    for (; created < _countof(directories); created++) {
        snprintfz(path, FILENAME_MAX, "%s%s", root, directories[created]);
        CHECK_PROTOCOLS(mkdir(path, 0700) == 0);
    }

    CHECK_PROTOCOLS(unittest_write(snmp.path, initial) && unittest_write(snmp6.path, initial6));
    CHECK_PROTOCOLS(symlink("net:[100]", netns_path) == 0);
    chart4 = procfile_open_no_log(snmp.path, " \t:", PROCFILE_FLAG_DEFAULT);
    chart6 = procfile_open_no_log(snmp6.path, " \t:", PROCFILE_FLAG_DEFAULT);
    CHECK_PROTOCOLS(chart4 && chart6);

    unittest_time = USEC_PER_SEC;
    chart4 = read_chart_mib(chart4, false, unittest_clock);
    unittest_time = 2 * USEC_PER_SEC;
    chart6 = read_chart_mib(chart6, true, unittest_clock);
    unittest_time += USEC_PER_SEC / 2;
    PROTOCOL_SAMPLE sample = collect_sample(unittest_clock);
    CHECK_PROTOCOLS(chart4 && chart6 && sample.available && !strcmp(sample.family, "IPv4+IPv6"));
    CHECK_PROTOCOLS(!strcmp(sample.namespace_id, "net:[100]"));
    CHECK_PROTOCOLS(TCP(ESTABLISHED) == 4 && isnan(TCP(RECEIVED)) && isnan(UDP(RECEIVED)));

    CHECK_PROTOCOLS(unittest_write(snmp.path, second) && unittest_write(snmp6.path, second6));
    unittest_time = 3 * USEC_PER_SEC;
    chart4 = read_chart_mib(chart4, false, unittest_clock);
    unittest_time = 6 * USEC_PER_SEC;
    chart6 = read_chart_mib(chart6, true, unittest_clock);
    CHECK_PROTOCOLS(chart4 && chart6);
    // Only the captured chart buffers still contain the second samples.
    CHECK_PROTOCOLS(unittest_write(snmp.path, changed) && unittest_write(snmp6.path, malformed6));
    unittest_time = 7 * USEC_PER_SEC;
    sample = collect_sample(unittest_clock);
    CHECK_PROTOCOLS(TCP(ESTABLISHED) == 6 && TCP(RECEIVED) == 2 && TCP(SENT) == 4.5 && TCP(SEGMENTS) == 6.5);
    // The IPv4 read interval is two seconds and the IPv6 interval is four.
    CHECK_PROTOCOLS(UDP(RECEIVED) == 3 && UDP(NO_PORT) == 1.75 && isnan(UDP(SENT)));

    // A configured chart override must not change the Function's source.
    procfile_close(chart4);
    chart4 = NULL;
    CHECK_PROTOCOLS(unittest_write(chart_path, initial));
    chart4 = procfile_open_no_log(chart_path, " \t:", PROCFILE_FLAG_DEFAULT);
    CHECK_PROTOCOLS(chart4);
    unittest_time = 8 * USEC_PER_SEC;
    chart4 = read_chart_mib(chart4, false, unittest_clock);
    chart6 = read_chart_mib(chart6, true, unittest_clock);
    CHECK_PROTOCOLS(chart4 && chart6);
    unittest_time = 11 * USEC_PER_SEC;
    sample = collect_sample(unittest_clock);
    // IPv4 falls back to a later dedicated read while IPv6 uses the chart read.
    CHECK_PROTOCOLS(TCP(ESTABLISHED) == 7 && TCP(SENT) == 1.25 && UDP(RECEIVED) == 2.25);
    CHECK_PROTOCOLS(isnan(TCP(RECEIVED)) && isnan(TCP(SEGMENTS)) && isnan(UDP(NO_PORT)));

    CHECK_PROTOCOLS(unittest_write(snmp.path, malformed));
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(isnan(TCP(ESTABLISHED)) && isnan(TCP(ERRORS)) && TCP(RECEIVED) == 2 && TCP(SENT) == 2);

    // Repeated or decreasing read times invalidate a rate for that MIB only.
    chart6 = read_chart_mib(chart6, true, unittest_clock);
    CHECK_PROTOCOLS(chart6);
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(TCP(RECEIVED) == 0 && isnan(UDP(RECEIVED)));
    unittest_time -= 3 * USEC_PER_SEC;
    chart6 = read_chart_mib(chart6, true, unittest_clock);
    CHECK_PROTOCOLS(chart6);
    unittest_time += 5 * USEC_PER_SEC;
    sample = collect_sample(unittest_clock);
    CHECK_PROTOCOLS(TCP(RECEIVED) == 0 && isnan(UDP(RECEIVED)));

    sample = collect_sample(unittest_clock);
    CHECK_PROTOCOLS(isnan(TCP(RECEIVED)) && isnan(UDP(RECEIVED)));
    unittest_time -= USEC_PER_SEC;
    sample = collect_sample(unittest_clock);
    CHECK_PROTOCOLS(isnan(TCP(RECEIVED)) && isnan(UDP(RECEIVED)));

    CHECK_PROTOCOLS(unlink(snmp6.path) == 0 && unittest_write(ipv6_disable_path, " \n"));
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(!strcmp(sample.family, "Unknown") && TCP(RECEIVED) == 0 && isnan(UDP(RECEIVED)));

    CHECK_PROTOCOLS(unittest_write(ipv6_disable_path, "-1\n"));
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(!strcmp(sample.family, "IPv4") && isnan(TCP(RECEIVED)) && isnan(UDP(RECEIVED)));
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(TCP(RECEIVED) == 0 && UDP(RECEIVED) == 0 && UDP(SENT) == 0);

    CHECK_PROTOCOLS(unittest_write(snmp6.path, second6) && unittest_write(snmp.path, changed));
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(!strcmp(sample.family, "IPv4+IPv6") && TCP(ESTABLISHED) == 7 && isnan(UDP(RECEIVED)));
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(TCP(RECEIVED) == 0 && UDP(RECEIVED) == 0);

    CHECK_PROTOCOLS(rename(snmp.path, previous_path) == 0);
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(!sample.available && isnan(TCP(ESTABLISHED)) && isnan(TCP(RECEIVED)));
    CHECK_PROTOCOLS(rename(previous_path, snmp.path) == 0);
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(sample.available && TCP(ESTABLISHED) == 7 && isnan(TCP(RECEIVED)));
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(TCP(RECEIVED) == 0);

    CHECK_PROTOCOLS(unlink(netns_path) == 0 && symlink("net:[200]", netns_path) == 0);
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(TCP(ESTABLISHED) == 7 && isnan(TCP(RECEIVED)) && !strcmp(sample.namespace_id, "net:[200]"));
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(TCP(RECEIVED) == 0);

    CHECK_PROTOCOLS(rename(snmp.path, previous_path) == 0 && unittest_write(snmp.path, changed));
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(TCP(ESTABLISHED) == 7 && isnan(TCP(RECEIVED)));

    // A kernel without IPv6 may expose neither snmp6 nor the module parameter.
    CHECK_PROTOCOLS(unlink(snmp6.path) == 0 && unlink(ipv6_disable_path) == 0);
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(!strcmp(sample.family, "Unknown") && isnan(UDP(RECEIVED)));
    CHECK_PROTOCOLS(sample.available && TCP(ESTABLISHED) == 7 && TCP(RECEIVED) == 0);

    CHECK_PROTOCOLS(unittest_write(registry_path, "protocol size sockets\nUDP 1152 0\nTCP 2368 1\nUDPv6 1344 0\n"));
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(!strcmp(sample.family, "Unknown") && isnan(UDP(RECEIVED)));
    CHECK_PROTOCOLS(unittest_write(registry_path, "protocol size sockets\nUDP 1152 0\n"));
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(!strcmp(sample.family, "Unknown") && isnan(UDP(RECEIVED)));

    CHECK_PROTOCOLS(unittest_write(registry_path, "protocol size sockets\nUDP 1152 0\nTCP 2368 1\ntruncated\n"));
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(!strcmp(sample.family, "Unknown") && isnan(UDP(RECEIVED)));

    CHECK_PROTOCOLS(unittest_write(registry_path, protocols4) && unittest_write(snmp.path, initial));
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(!strcmp(sample.family, "IPv4") && isnan(UDP(RECEIVED)));
    CHECK_PROTOCOLS(unittest_write(snmp.path, second));
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(TCP(RECEIVED) == 2 && UDP(RECEIVED) == 1 && UDP(NO_PORT) == 1);

    // A malformed parameter is inconclusive even with an IPv4-only registry.
    CHECK_PROTOCOLS(unittest_write(ipv6_disable_path, "invalid\n"));
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(!strcmp(sample.family, "Unknown") && isnan(UDP(RECEIVED)));
    // An open error other than ENOENT must not activate the fallback.
    CHECK_PROTOCOLS(unlink(ipv6_disable_path) == 0 && symlink("disable", ipv6_disable_path) == 0);
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(!strcmp(sample.family, "Unknown") && isnan(UDP(RECEIVED)));
    CHECK_PROTOCOLS(unlink(ipv6_disable_path) == 0 && unittest_write(snmp6.path, second6));
    sample = unittest_next_sample();
    CHECK_PROTOCOLS(!strcmp(sample.family, "IPv4+IPv6") && isnan(UDP(RECEIVED)));

cleanup:
    procfile_close(chart4);
    procfile_close(chart6);
    reset_sources();
    unlink(snmp.path);
    unlink(snmp6.path);
    unlink(netns_path);
    unlink(ipv6_disable_path);
    unlink(chart_path);
    unlink(previous_path);
    unlink(registry_path);
    while (created > 0) {
        snprintfz(path, FILENAME_MAX, "%s%s", root, directories[--created]);
        rmdir(path);
    }
    rmdir(root);

#undef UDP
#undef TCP
#undef CHECK_PROTOCOLS
    return errors;
}
