package supervisor

import (
	"encoding/json"
	"strings"
	"testing"
)

func input(kv ...string) json.RawMessage {
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	b, _ := json.Marshal(m)
	return b
}

func read(path string) (string, json.RawMessage) {
	return "Read `" + path + "`", input("file_path", path)
}

func shell(cmd string) (string, json.RawMessage) {
	return cmd, input("command", cmd)
}

func edit(path string) (string, json.RawMessage) {
	return "Edit `" + path + "`", input("file_path", path, "old_string", "a", "new_string", "b")
}

// kinds feeds calls to a fresh supervisor and returns the decision kinds.
func kinds(t *testing.T, s *Supervisor, calls ...[2]any) []Kind {
	t.Helper()
	var out []Kind
	for _, c := range calls {
		out = append(out, s.Observe(c[0].(string), c[1].(json.RawMessage)).Kind)
	}
	return out
}

func tc(title string, in json.RawMessage) [2]any { return [2]any{title, in} }

func firstOf(ks []Kind, k Kind) int {
	for i, got := range ks {
		if got == k {
			return i + 1 // the call number, counting from 1
		}
	}
	return 0
}

// The planner that overflowed read .konveyor/analysis.json 20 times
// (2026-12-08, MiniCPM5). Paging a big file is normal, so the rule waits.
func TestRepeatedReadSteersThenStops(t *testing.T) {
	s := New()
	var calls [][2]any
	for range 20 {
		calls = append(calls, tc(read("/workspace/repo/.konveyor/analysis.json")))
	}
	ks := kinds(t, s, calls...)
	if got := firstOf(ks, Steer); got != readSteerAt {
		t.Errorf("first steer at read %d, want %d", got, readSteerAt)
	}
	if got := firstOf(ks, Stop); got != readStopAt {
		t.Errorf("stop at read %d, want %d", got, readStopAt)
	}
	steers := 0
	for _, k := range ks {
		if k == Steer {
			steers++
		}
	}
	if steers != 1 {
		t.Errorf("%d steers, want 1 (each rule steers once per key)", steers)
	}
	for i, k := range ks[readStopAt:] {
		if k != None {
			t.Errorf("call %d after the stop got %v, want None", readStopAt+i+1, k)
		}
	}
}

// Re-reading a file after editing it is how editing works.
func TestEditResetsReadCount(t *testing.T) {
	s := New()
	for range 50 {
		for _, c := range [][2]any{tc(read("src/A.java")), tc(read("src/A.java")), tc(edit("src/A.java"))} {
			if d := s.Observe(c[0].(string), c[1].(json.RawMessage)); d.Kind != None {
				t.Fatalf("read/edit loop got %+v, want None", d)
			}
		}
	}
}

// The messaging phase spent 15 minutes on python zipfile scripts and
// javap against jars in ~/.m2 (2026-12-08, MiniCPM5).
func TestJarInspectionSteersOnSecondHitAndStops(t *testing.T) {
	s := New()
	jar := "/home/harness/.m2/repository/io/smallrye/reactive/smallrye-reactive-messaging-api/4.18.0/x.jar"
	var calls [][2]any
	for i := range 12 {
		if i%2 == 0 {
			calls = append(calls, tc(shell("python3 - <<'EOF'\nimport zipfile\nz = zipfile.ZipFile('"+jar+"')\nprint(len(z.namelist()))\nEOF")))
		} else {
			calls = append(calls, tc(shell("javap -v -p /tmp/z4/Emitter"+strings.Repeat("x", i)+".class")))
		}
	}
	ks := kinds(t, s, calls...)
	if got := firstOf(ks, Steer); got != deadEndSteerAt {
		t.Errorf("first steer at call %d, want %d", got, deadEndSteerAt)
	}
	if got := firstOf(ks, Stop); got != deadEndStopAt {
		t.Errorf("stop at call %d, want %d", got, deadEndStopAt)
	}
}

func TestDeadEndMessages(t *testing.T) {
	cases := []struct {
		cmd, want string
	}{
		{"find /home/harness/.m2/repository -name '*.jar'", "Maven cache"},
		{"mvn -X package", "Maven cache"},
		{"unzip -l /tmp/a.jar", "jar files"},
		{"jar tf lib.jar", "jar files"},
		{"curl -sL https://github.com/smallrye/smallrye-reactive-messaging", "network"},
	}
	for _, tc := range cases {
		s := New()
		s.Observe(shell(tc.cmd))
		d := s.Observe(shell(tc.cmd + " "))
		if d.Kind != Steer || d.Rule != "dead-end" || !strings.Contains(d.Message, tc.want) {
			t.Errorf("%q: got %+v, want a dead-end steer mentioning %q", tc.cmd, d, tc.want)
		}
	}
}

// Calls that look like dead ends but are not.
func TestNotDeadEnds(t *testing.T) {
	for _, cmd := range []string{
		"ls -la target/coolstore.jar",
		"mvn -q -o package -DskipTests",
		"/opt/skills/javaee-to-quarkus/scripts/check-compile",
		"grep -rn 'javax.jms' src/main/java",
	} {
		s := New()
		for i := range 3 {
			// Vary the call so the repeated-command rule stays out of it.
			if d := s.Observe(shell(cmd + strings.Repeat(" ", i))); d.Kind != None {
				t.Errorf("%q: got %+v, want None", cmd, d)
			}
		}
	}
}

func TestRepeatedCommandSteersThenStops(t *testing.T) {
	s := New()
	var calls [][2]any
	for range repeatStopAt {
		calls = append(calls, tc(shell("cd /workspace/repo && git status --short")))
	}
	ks := kinds(t, s, calls...)
	if got := firstOf(ks, Steer); got != repeatSteerAt {
		t.Errorf("first steer at call %d, want %d", got, repeatSteerAt)
	}
	if got := firstOf(ks, Stop); got != repeatStopAt {
		t.Errorf("stop at call %d, want %d", got, repeatStopAt)
	}
}

// Fix, rebuild, fix, rebuild: the same build command after each edit is
// the normal loop, whether the edit is a tool call or a shell command.
func TestBuildAfterEachEditIsNotARepeat(t *testing.T) {
	build := "/opt/skills/javaee-to-quarkus/scripts/check-compile"
	edits := []func() (string, json.RawMessage){
		func() (string, json.RawMessage) { return edit("pom.xml") },
		func() (string, json.RawMessage) { return shell("sed -i 's/javax/jakarta/' src/A.java") },
		func() (string, json.RawMessage) { return shell("cat > src/B.java <<'EOF'\nclass B {}\nEOF") },
		func() (string, json.RawMessage) { return shell("git commit -am wip") },
	}
	s := New()
	for i := range 40 {
		for _, c := range [][2]any{tc(edits[i%len(edits)]()), tc(shell(build))} {
			if d := s.Observe(c[0].(string), c[1].(json.RawMessage)); d.Kind != None {
				t.Fatalf("round %d: got %+v, want None", i, d)
			}
		}
	}
}

// Output redirected to /dev/null or merged into stdout is not an edit.
func TestRedirectToDevNullIsNotAnEdit(t *testing.T) {
	for _, cmd := range []string{"ls foo 2>/dev/null", "mvn package 2>&1", "grep x a > /dev/null"} {
		if shellEdit.MatchString(cmd) {
			t.Errorf("%q matched as a shell edit", cmd)
		}
	}
	for _, cmd := range []string{"echo x > a.txt", "sed -i 's/a/b/' f", "printf x >> log", "cp a b"} {
		if !shellEdit.MatchString(cmd) {
			t.Errorf("%q did not match as a shell edit", cmd)
		}
	}
}

// A healthy MiniCPM5 phase (arm C messaging, 2026-12-08): a few re-reads,
// one check-compile per round, edits in between. Never steered.
func TestHealthyPhaseIsLeftAlone(t *testing.T) {
	s := New()
	files := []string{"ShoppingCartOrderProcessor.java", "OrderServiceMDB.java", "InventoryNotificationMDB.java"}
	for round := range 3 {
		for _, f := range files {
			for _, c := range [][2]any{tc(read("src/main/java/com/redhat/coolstore/service/" + f)), tc(edit("src/main/java/com/redhat/coolstore/service/" + f))} {
				if d := s.Observe(c[0].(string), c[1].(json.RawMessage)); d.Kind != None {
					t.Fatalf("round %d %s: got %+v", round, f, d)
				}
			}
		}
		if d := s.Observe(shell("/opt/skills/javaee-to-quarkus/scripts/check-compile")); d.Kind != None {
			t.Fatalf("round %d build: got %+v", round, d)
		}
	}
}
