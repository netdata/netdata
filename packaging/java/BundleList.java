// SPDX-License-Identifier: GPL-3.0-or-later

import java.nio.file.Files;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.List;
import org.netdata.start.Launcher;

/** Writes the list of the files that the launcher checks at the start of an application. */
public final class BundleList {
    public static void main(String[] args) throws Exception {
        List<String> lines = new ArrayList<>();
        for (int i = 1; i < args.length; i++) {
            Path file = Path.of(args[i]);
            String checksum = Launcher.checksum(file);
            if (checksum == null) throw new IllegalArgumentException("Cannot read " + file);
            lines.add(checksum + " " + file.getFileName());
        }
        Files.write(Path.of(args[0]), lines);
    }
}
