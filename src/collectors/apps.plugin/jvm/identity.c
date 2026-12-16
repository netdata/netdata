// SPDX-License-Identifier: GPL-3.0-or-later
#include "../apps_plugin.h"
#include "../apps-cgroups-enrichment.h"
#include "identity.h"

static void hash_key(const char *text, char key[JVM_HASH_SIZE]) {
    ND_UUID id = UUID_generate_from_hash(text, strlen(text));
    uuid_unparse_lower_compact(id.uuid, key);
}

void jvm_process_key(JVM_OWNER owner, const char *boot, char key[JVM_HASH_SIZE]) {
    char text[128];
    snprintfz(text, sizeof(text) - 1, "%s:%"PRIu64":%"PRIu64":%"PRIu64,
              boot, owner.pid, owner.start_ticks, owner.uid);
    hash_key(text, key);
}

// Omit an unsafe or long label as a whole. Never use a display label as a key.
static void label(char *dst, size_t size, const char *src) {
    static const char safe[] = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_.:@/+";
    size_t n = strlen(src);
    if (n && n < size && strspn(src, safe) == n)
        memcpy(dst, src, n + 1);
}

static bool component(const char *name, const char *suffix, size_t n) {
    size_t len = strlen(suffix);
    return n > len && !memcmp(name + n - len, suffix, len);
}

// Accept only host system-manager slices. User managers and delegated subtrees can
// contain units with exactly the same leaf name as a service on the host.
static const char *system_leaf(const char *path) {
    if (strncmp(path, "/system.slice/", 14))
        return NULL;
    const char *name = path + 14;
    const char *slash;
    while ((slash = strchr(name, '/'))) {
        if (!component(name, ".slice", slash - name))
            return NULL;
        name = slash + 1;
    }
    return name;
}

static bool docker_id(const char *path, const char *leaf, char id[65]) {
    const char *start;
    if (leaf && !strncmp(leaf, "docker-", 7) && strlen(leaf) == 77 && !strcmp(leaf + 71, ".scope"))
        start = leaf + 7;
    else if (!strncmp(path, "/docker/", 8) && strlen(path + 8) == 64)
        start = path + 8;
    else
        return false;
    if (strspn(start, "0123456789abcdef") != 64)
        return false;
    memcpy(id, start, 64);
    id[64] = '\0';
    return true;
}

void jvm_role(struct pid_stat *p, JVM_ROLE *r) {
    *r = (JVM_ROLE){.sightings = p->jvm_sightings};
    if (p->jvm_rss_collected)
        r->rss = (JVM_SIGNAL){JVM_SIGNAL_PRESENT, p->jvm_rss_bytes};
    if (!p->cgroup_path)
        return;
    const struct pid_stat *parent = p->parent;
    if (parent && parent->updated && parent->pid == p->ppid && parent->starttime <= p->starttime) {
        r->parent_pid = parent->pid;
        r->parent_start_ticks = parent->starttime;
        r->same_cgroup = p->cgroup_path == parent->cgroup_path;
        r->init_parent = parent->comm_orig && !strcmp(string2str(parent->comm_orig), "docker-init");
    }

    const char *path = string2str(p->cgroup_path);
    const char *leaf = system_leaf(path);
    char id[65];
    if (docker_id(path, leaf, id)) {
        r->scope = JVM_DOCKER;
        hash_key(id, r->key);
        r->primary = p->jvm_ns_depth == 2 && (p->jvm_ns_pid == 1 ||
                     (parent && r->same_cgroup && r->init_parent && parent->jvm_ns_depth == 2 && parent->jvm_ns_pid == 1));
        APPS_PROCESS_ENRICHMENT e;
        apps_process_enrichment_fill(p, &e);
        label(r->container, sizeof(r->container), e.docker_container_name);
        label(r->image, sizeof(r->image), e.docker_image);
    }
    else if (leaf && component(leaf, ".service", strlen(leaf))) {
        r->scope = JVM_SERVICE;
        hash_key(leaf, r->key);
        label(r->service, sizeof(r->service), leaf);
        r->primary = parent && r->parent_pid == 1 && p->jvm_ns_depth == 1 && parent->jvm_ns_depth == 1 &&
                     parent->comm_orig && !strcmp(string2str(parent->comm_orig), "systemd");
    }
    else if (p->jvm_name) {
        label(r->name, sizeof(r->name), string2str(p->jvm_name));
        r->name_min_java = p->jvm_name_min_java;
    }
}
