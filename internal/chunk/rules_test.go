package chunk

import "testing"

func TestRulesFileLoads(t *testing.T) {
	if rulesErr != nil {
		t.Fatalf("embedded rules: %v", rulesErr)
	}
	for _, bad := range []string{
		`{"rules":[]}`,
		`{"rules":[{"class":"maybe","reason":"x","any":true}]}`,
		`{"rules":[{"class":"review","any":true}]}`,
		`{"rules":[{"class":"review","reason":"x","names":["a"]}]}`,
		`{"rules":[{"class":"review","reason":"x"},{"class":"review","reason":"y","any":true}]}`,
		`{"rules":[{"class":"review","reason":"x","globs":["["]},{"class":"review","reason":"y","any":true}]}`,
		`not json`,
	} {
		if _, err := loadRules([]byte(bad)); err == nil {
			t.Errorf("loadRules(%s): want an error", bad)
		}
	}
}

// Every row of the rules table, in order: first match wins.
func TestClassify(t *testing.T) {
	for _, c := range []struct {
		facts  fileFacts
		class  string
		reason string
		test   bool
	}{
		// review: dependency manifests, code owners, prompts and agent instructions, ahead of docs and tests
		{fileFacts{Path: "go.mod"}, ClassReview, "dependency manifest", false},
		{fileFacts{Path: "web/package.json"}, ClassReview, "dependency manifest", false},
		{fileFacts{Path: "requirements.txt"}, ClassReview, "dependency manifest", false},
		{fileFacts{Path: "tools/requirements-dev.txt"}, ClassReview, "dependency manifest", false},
		{fileFacts{Path: "pyproject.toml"}, ClassReview, "dependency manifest", false},
		{fileFacts{Path: "crate/Cargo.toml"}, ClassReview, "dependency manifest", false},
		{fileFacts{Path: "Gemfile"}, ClassReview, "dependency manifest", false},
		{fileFacts{Path: ".github/CODEOWNERS"}, ClassReview, "code owners", false},
		{fileFacts{Path: "docs/CODEOWNERS"}, ClassReview, "code owners", false},
		{fileFacts{Path: "CLAUDE.md"}, ClassReview, "agent instructions", false},
		{fileFacts{Path: "svc/AGENTS.md"}, ClassReview, "agent instructions", false},
		{fileFacts{Path: "plugins/x/SKILL.md"}, ClassReview, "agent instructions", false},
		{fileFacts{Path: "app/prompts/triage.md"}, ClassReview, "prompt or agent instructions", false},
		{fileFacts{Path: "ruleset/classifier_system.md"}, ClassReview, "prompt or agent instructions", false},
		{fileFacts{Path: "skills/deploy/notes.md"}, ClassReview, "prompt or agent instructions", false},
		{fileFacts{Path: "agents/reviewer.md"}, ClassReview, "prompt or agent instructions", false},
		{fileFacts{Path: ".claude/commands/go.md"}, ClassReview, "prompt or agent instructions", false},
		{fileFacts{Path: ".agents/a.md"}, ClassReview, "prompt or agent instructions", false},
		{fileFacts{Path: "prompts/readme.txt"}, ClassFold, "docs", false}, // only .md under those directories
		// exclude: lockfiles, exact generated suffixes, the header on base, binary
		{fileFacts{Path: "go.sum"}, ClassExclude, "lockfile", false},
		{fileFacts{Path: "web/package-lock.json"}, ClassExclude, "lockfile", false},
		{fileFacts{Path: "yarn.lock"}, ClassExclude, "lockfile", false},
		{fileFacts{Path: "pnpm-lock.yaml"}, ClassExclude, "lockfile", false},
		{fileFacts{Path: "poetry.lock"}, ClassExclude, "lockfile", false},
		{fileFacts{Path: "uv.lock"}, ClassExclude, "lockfile", false},
		{fileFacts{Path: "Cargo.lock"}, ClassExclude, "lockfile", false},
		{fileFacts{Path: "api/v1/widget.pb.go"}, ClassExclude, "generated file suffix", false},
		{fileFacts{Path: "api/v1/widget_grpc.pb.go"}, ClassExclude, "generated file suffix", false},
		{fileFacts{Path: "api/v1/widget.pb.gw.go"}, ClassExclude, "generated file suffix", false},
		{fileFacts{Path: "api/v1/widgetconnect/widget.connect.go"}, ClassExclude, "generated file suffix", false},
		{fileFacts{Path: "py/widget_pb2.py"}, ClassExclude, "generated file suffix", false},
		{fileFacts{Path: "py/widget_pb2.pyi"}, ClassExclude, "generated file suffix", false},
		{fileFacts{Path: "static/app.min.js"}, ClassExclude, "generated file suffix", false},
		{fileFacts{Path: "static/app.min.css"}, ClassExclude, "generated file suffix", false},
		{fileFacts{Path: "remoteconn/connect.go"}, ClassReview, "code", false}, // a name, not the .connect.go suffix
		{fileFacts{Path: "store/store_gen.go", BaseGenerated: true}, ClassExclude, "generated header on base", false},
		{fileFacts{Path: "store/store_test.go", BaseGenerated: true}, ClassExclude, "generated header on base", false},
		{fileFacts{Path: "store/store_gen.go", HeaderRemoved: true}, ClassReview, "generated header removed", false},
		{fileFacts{Path: "store/store_test.go", HeaderRemoved: true}, ClassReview, "generated header removed", false},
		{fileFacts{Path: "assets/logo.bin", Binary: true}, ClassExclude, "binary", false},
		{fileFacts{Path: "docs/diagram.png", Binary: true}, ClassExclude, "binary", false},
		// fold: tests (conditions applied later), docs, vendor, a new file with the header
		{fileFacts{Path: "server/handler_test.go"}, ClassFold, "new test code", true},
		{fileFacts{Path: "web/src/a.test.ts"}, ClassFold, "new test code", true},
		{fileFacts{Path: "web/src/a.spec.tsx"}, ClassFold, "new test code", true},
		{fileFacts{Path: "py/test_widget.py"}, ClassFold, "new test code", true},
		{fileFacts{Path: "py/widget_test.py"}, ClassFold, "new test code", true},
		{fileFacts{Path: "server/testdata/req.json"}, ClassFold, "new test code", true},
		{fileFacts{Path: "web/__tests__/a.js"}, ClassFold, "new test code", true},
		{fileFacts{Path: "e2e/login.ts"}, ClassFold, "new test code", true},
		{fileFacts{Path: "fixtures/widgets.yaml"}, ClassFold, "new test code", true},
		{fileFacts{Path: "README.md"}, ClassFold, "docs", false},
		{fileFacts{Path: "site/page.MDX"}, ClassFold, "docs", false},
		{fileFacts{Path: "notes.txt"}, ClassFold, "docs", false},
		{fileFacts{Path: "guide.rst"}, ClassFold, "docs", false},
		{fileFacts{Path: "img/arch.svg"}, ClassFold, "docs", false},
		{fileFacts{Path: "docs/build.sh"}, ClassFold, "docs", false},
		{fileFacts{Path: "vendor/example.com/lib/lib.go"}, ClassFold, "vendored", false},
		{fileFacts{Path: "store/store_gen.go", NewGenerated: true}, ClassFold, "generated header on a new file", false},
		// review: everything else, gen/, dist/ and mocks/ included
		{fileFacts{Path: "gen/client.go"}, ClassReview, "code", false},
		{fileFacts{Path: "dist/bundle.js"}, ClassReview, "code", false},
		{fileFacts{Path: "mocks/store.go"}, ClassReview, "code", false},
		{fileFacts{Path: "Makefile"}, ClassReview, "code", false},
	} {
		class, reason, test := classify(c.facts)
		if class != c.class || reason != c.reason || test != c.test {
			t.Errorf("%+v: got %s/%q/%v, want %s/%q/%v", c.facts, class, reason, test, c.class, c.reason, c.test)
		}
	}
}

func TestIsGenerated(t *testing.T) {
	for _, c := range []struct {
		src  string
		want bool
	}{
		{"// Code generated by protoc-gen-go. DO NOT EDIT.\n\npackage x\n", true},
		{"//go:build linux\n\n// Code generated by stringer; DO NOT EDIT.\npackage x\n", true},
		{"/* license */\n// Code generated by tool. DO NOT EDIT.\r\npackage x\n", true},
		{"package x\n\n// Code generated by tool. DO NOT EDIT.\n", false},
		{"// Code generated by tool. Edit freely.\npackage x\n", false},
		{"", false},
	} {
		if got := isGenerated([]byte(c.src)); got != c.want {
			t.Errorf("isGenerated(%q) = %v, want %v", c.src, got, c.want)
		}
	}
}
