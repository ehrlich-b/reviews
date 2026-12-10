package chunk

import "testing"

func TestParseDiffHeaders(t *testing.T) {
	diff := `diff --git a/dir with space/a.txt b/dir with space/a.txt
index 1111111..2222222 100644
--- a/dir with space/a.txt
+++ b/dir with space/a.txt
@@ -1,2 +1,2 @@ heading
 keep
-old
\ No newline at end of file
+new
\ No newline at end of file
diff --git "a/caf\303\251.txt" "b/caf\303\251.txt"
deleted file mode 100644
index 3333333..0000000
--- "a/caf\303\251.txt"
+++ /dev/null
@@ -1 +0,0 @@
-gone
diff --git a/run.sh b/run.sh
old mode 100644
new mode 100755
diff --git a/old name.go b/new name.go
similarity index 90%
rename from old name.go
rename to new name.go
index 4444444..5555555 100644
--- a/old name.go
+++ b/new name.go
@@ -3 +3 @@ func A() {
-	return 1
+	return 2
diff --git a/logo.png b/logo.png
new file mode 100644
index 0000000..6666666
GIT binary patch
literal 4
LcmZQzWMT#Y01f~L

literal 0
HcmV?d00001

diff --git a/vendor/lib b/vendor/lib
index 7777777..8888888 160000
--- a/vendor/lib
+++ b/vendor/lib
@@ -1 +1 @@
-Subproject commit 7777777777777777777777777777777777777777
+Subproject commit 8888888888888888888888888888888888888888
`
	files, err := parseDiff(diff)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 6 {
		t.Fatalf("got %d files", len(files))
	}
	a := files[0]
	if a.path() != "dir with space/a.txt" || a.Status != 'M' || len(a.Hunks) != 1 || a.Hunks[0].Context != "heading" {
		t.Errorf("spaces in the path: %+v", a)
	}
	if ad, de := a.changed(); ad != 1 || de != 1 {
		t.Errorf("no-newline markers are not lines: +%d -%d", ad, de)
	}
	if d := files[1]; d.path() != "café.txt" || d.Status != 'D' || d.NewPath != "" {
		t.Errorf("quoted deleted path: %+v", d)
	}
	if m := files[2]; m.OldMode != "100644" || m.NewMode != "100755" || len(m.Hunks) != 0 {
		t.Errorf("mode only: %+v", m)
	}
	if r := files[3]; r.Status != 'R' || r.OldPath != "old name.go" || r.NewPath != "new name.go" || r.Hunks[0].OldLines != 1 {
		t.Errorf("rename: %+v", r)
	}
	if b := files[4]; !b.Binary || b.Status != 'A' || b.path() != "logo.png" {
		t.Errorf("binary: %+v", b)
	}
	if s := files[5]; !s.Submodule || len(s.Hunks) != 1 {
		t.Errorf("submodule: %+v", s)
	}
}

func TestParseDiffErrors(t *testing.T) {
	for _, d := range []string{
		"diff --git a/x b/x\n@@ -1 +1 @@\n",             // ends inside a hunk
		"diff --git a/x b/x\n@@ -1 +1 @@\n-a\n-b\n+c\n", // more deleted lines than the header
		"diff --git a/x b/x\n@@ bad @@\n",               // header
		"diff --git a/x b/x\n@@ -1 +1 @@\n?a\n",         // a line no diff writes
		"diff --git \"a/x b/x\n",                        // unterminated quote
		"diff --git a/x b/x\n--- \"a/\\9\"\n+++ b/x\n",  // bad escape
	} {
		if _, err := parseDiff(d); err == nil {
			t.Errorf("parseDiff(%q): want an error", d)
		}
	}
}

func TestSubmoduleChunk(t *testing.T) {
	diff := "diff --git a/vendor/lib b/vendor/lib\nindex 7777777..8888888 160000\n--- a/vendor/lib\n+++ b/vendor/lib\n" +
		"@@ -1 +1 @@\n-Subproject commit 7777777777777777777777777777777777777777\n" +
		"+Subproject commit 8888888888888888888888888888888888888888\n"
	d := Build(Input{Diff: diff, Base: Files{}, Head: Files{}})
	mustOK(t, d)
	if len(d.Chunks) != 1 || d.Chunks[0].Reason != "vendored; submodule" || d.Chunks[0].Added != 1 {
		t.Errorf("submodule: %s", dump(d))
	}
}
