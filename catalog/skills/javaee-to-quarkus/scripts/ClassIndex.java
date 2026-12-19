// ClassIndex: list every public class an application can use, one per line:
//
//   <simple name> TAB <fully qualified name> TAB <where: "jdk" or the jar's file name>
//
// Usage: java ClassIndex.java <classpath file>
//
// The classpath file is what `mvn dependency:build-classpath -Dmdep.outputFile=...` writes. JDK
// classes come from packages a JDK module exports to everyone, so internal packages (sun.*,
// jdk.internal.*) are left out. Nested classes are listed as Outer.Inner. Needs only a JDK (11+),
// which runs this source file directly; find-class builds and caches the index.
import java.io.IOException;
import java.lang.module.ModuleDescriptor;
import java.net.URI;
import java.nio.file.FileSystem;
import java.nio.file.FileSystems;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.Set;
import java.util.TreeSet;
import java.util.stream.Stream;
import java.util.zip.ZipFile;

public class ClassIndex {
    private static final Set<String> lines = new TreeSet<>();

    public static void main(String[] args) throws IOException {
        FileSystem jrt = FileSystems.getFileSystem(URI.create("jrt:/"));
        for (Module m : ModuleLayer.boot().modules()) {
            ModuleDescriptor d = m.getDescriptor();
            for (ModuleDescriptor.Exports e : d.exports()) {
                if (e.isQualified()) continue;
                Path dir = jrt.getPath("/modules", d.name(), e.source().replace('.', '/'));
                if (!Files.isDirectory(dir)) continue;
                try (Stream<Path> files = Files.list(dir)) {
                    files.forEach(p -> add(e.source().replace('.', '/') + "/" + p.getFileName(), "jdk"));
                }
            }
        }
        if (args.length > 0 && Files.exists(Path.of(args[0]))) {
            String cp = Files.readString(Path.of(args[0])).trim();
            for (String entry : cp.split(java.io.File.pathSeparator)) {
                if (!entry.endsWith(".jar") || !Files.isRegularFile(Path.of(entry))) continue;
                String where = Path.of(entry).getFileName().toString();
                try (ZipFile zip = new ZipFile(entry)) {
                    zip.stream().forEach(z -> add(z.getName(), where));
                } catch (IOException ignored) {
                    // An unreadable jar contributes nothing; the compiler reports it if it matters.
                }
            }
        }
        lines.forEach(System.out::println);
    }

    private static void add(String entry, String where) {
        if (!entry.endsWith(".class") || entry.startsWith("META-INF/")) return;
        String path = entry.substring(0, entry.length() - ".class".length());
        if (path.endsWith("module-info") || path.endsWith("package-info")) return;
        int slash = path.lastIndexOf('/');
        String name = path.substring(slash + 1);
        // Skip anonymous and local classes (Outer$1, Outer$1Local); keep Outer$Inner as Outer.Inner.
        for (String part : name.split("\\$")) {
            if (part.isEmpty() || Character.isDigit(part.charAt(0))) return;
        }
        String fqcn = path.replace('/', '.').replace('$', '.');
        String simple = name.substring(name.lastIndexOf('$') + 1);
        lines.add(simple + "\t" + fqcn + "\t" + where);
    }
}
