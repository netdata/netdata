// SPDX-License-Identifier: GPL-3.0-or-later
#include "launch.h"

#include <string.h>
#include <strings.h>

static bool identifier(const char *s, size_t n) {
    bool first = true;
    for (size_t i = 0; i < n; i++) {
        char c = s[i];
        if ((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' ||
            (!first && c >= '0' && c <= '9'))
            first = false;
        else if (!first && c == '.')
            first = true;
        else
            return false;
    }
    return !first;
}

static bool display_name(const char *s, size_t n, char *name) {
    static const char safe[] = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.-";
    static const char *const generic[] = {"app", "application", "main", "launcher", "jarlauncher", "warlauncher",
                                          "propertieslauncher", "java"};
    if (!n || n >= JVM_NAME_SIZE || *s == '.' || *s == '-' || *s == '_' || strspn(s, safe) < n)
        return false;
    for (size_t i = 0; i < sizeof(generic) / sizeof(*generic); i++)
        if (n == strlen(generic[i]) && !strncasecmp(s, generic[i], n))
            return false;
    memcpy(name, s, n);
    name[n] = '\0';
    return true;
}

static bool module_name(const char *s, char *name) {
    size_t n = strcspn(s, "/");
    if (s[n] && !identifier(s + n + 1, strlen(s + n + 1)))
        return false;
    return identifier(s, n) && display_name(s, n, name);
}

// Only skip options with known arity. Treat an unknown operand as a reason to stop, never as a name.
static int option_operands(const char *arg) {
    static const char *const paired[] = {
        "-cp", "-classpath", "-p", "--class-path", "--module-path", "--upgrade-module-path",
        "--add-modules", "--limit-modules", "--add-reads", "--add-exports", "--add-opens",
        "--patch-module", "--enable-native-access"
    };
    static const char *const flags[] = {
        "-server", "-client", "-ea", "-da", "-esa", "-dsa", "-enableassertions", "-disableassertions",
        "-Xint", "-Xcomp", "-Xmixed", "-Xrs", "-Xbatch", "-Xnoclassgc", "-Xverify:none", "-noverify",
        "-verbose", "--enable-preview", "--show-module-resolution", "-showversion", "--show-version"
    };
    static const char *const prefixes[] = {
        "-D", "-XX:", "-Xms", "-Xmx", "-Xss", "-Xmn", "-Xlog:", "-Xloggc:", "-Xbootclasspath/a:",
        "-Xshare:", "-javaagent:", "-agentlib:", "-agentpath:", "-verbose:", "-ea:", "-da:",
        "--illegal-access="
    };
    for (size_t i = 0; i < sizeof(paired) / sizeof(*paired); i++) {
        const char *option = paired[i];
        if (!strcmp(arg, option))
            return 1;
        size_t n = strlen(option);
        if (option[1] == '-' && !strncmp(arg, option, n) && arg[n] == '=' && arg[n + 1])
            return 0;
    }
    for (size_t i = 0; i < sizeof(flags) / sizeof(*flags); i++)
        if (!strcmp(arg, flags[i]))
            return 0;
    for (size_t i = 0; i < sizeof(prefixes) / sizeof(*prefixes); i++)
        if (!strncmp(arg, prefixes[i], strlen(prefixes[i])))
            return 0;
    return -1;
}

bool jvm_launch_name(const char *argv, size_t bytes, char name[JVM_NAME_SIZE], uint8_t *min_java) {
    *min_java = 0;
    if (!bytes || argv[bytes - 1])
        return false;

    const char *exe = strrchr(argv, '/');
    if (strcmp(exe ? exe + 1 : argv, "java"))
        return false;

    const char *end = argv + bytes;
    const char *next = argv + strlen(argv) + 1;
    while (next < end) {
        const char *arg = next;
        next += strlen(arg) + 1;
        if (!strcmp(arg, "-jar")) {
            if (next == end || *next == '@' || *next == '-')
                return false;
            const char *base = strrchr(next, '/');
            base = base ? base + 1 : next;
            size_t n = strlen(base);
            return n > 4 && !strcasecmp(base + n - 4, ".jar") && display_name(base, n - 4, name);
        }
        if (!strcmp(arg, "-m") || !strcmp(arg, "--module") || !strncmp(arg, "--module=", 9)) {
            if (*min_java < 9)
                *min_java = 9;
            const char *target = strchr(arg, '=');
            return target ? module_name(target + 1, name) : next < end && module_name(next, name);
        }
        if (*arg != '-') {
            if (!identifier(arg, strlen(arg)))
                return false;
            const char *base = strrchr(arg, '.');
            base = base ? base + 1 : arg;
            return display_name(base, strlen(base), name);
        }

        int operands = option_operands(arg);
        if (operands < 0)
            return false;
        if (operands) {
            if (next == end || *next == '@' || *next == '-')
                return false;
            // Older JVMs can ignore an unknown flag and treat its operand as the main class.
            // Skipping that class would expose the first application argument instead.
            if (!strcmp(arg, "--enable-native-access"))
                *min_java = 17;
            else if (*min_java < 9 && strcmp(arg, "-cp") && strcmp(arg, "-classpath"))
                *min_java = 9;
            next += strlen(next) + 1;
        }
    }
    return false;
}
