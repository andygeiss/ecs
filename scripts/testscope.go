//go:build ignore

// Copy this file to scripts/testscope.go. It runs from source and is never
// linked into the product. See operations/ci.md in the engineering baseline.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"go/ast"
	"go/doc"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type pkg struct {
	Dir, ImportPath                              string
	Imports, TestImports, XTestImports           []string
	GoFiles, CgoFiles, TestGoFiles, XTestGoFiles []string
	EmbedFiles, TestEmbedFiles, XTestEmbedFiles  []string
}

type state struct {
	Head, Toolchain, Base, Reason string
	Files, Packages               []string
	Seconds                       float64
	Required                      map[string][]string
}

func git(root string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	b, err := cmd.Output()
	return strings.TrimSuffix(string(b), "\n"), err
}

func recordPath(root string) (string, error) {
	prefix, err := git(root, "rev-parse", "--show-prefix")
	if err != nil {
		return "", err
	}
	return git(root, "rev-parse", "--path-format=absolute", "--git-path", "testscope-"+strings.ReplaceAll(prefix, "/", "-")+"result.json")
}

func (s *state) changes(root string, work bool) {
	s.Reason = "no verified ancestor on this toolchain"
	name, err := recordPath(root)
	if err != nil {
		return
	}
	data, err := os.ReadFile(name)
	var last state
	if err != nil || json.Unmarshal(data, &last) != nil || last.Toolchain != s.Toolchain || len(last.Head) != 40 {
		return
	}
	if _, err := git(root, "merge-base", "--is-ancestor", last.Head, s.Head); err != nil {
		return
	}
	s.Base = last.Head
	parts := [][]string{{"diff", "--relative", "--name-only", "--no-renames", "-z", s.Base, s.Head, "--", "."}}
	if work {
		parts = append(parts,
			[]string{"diff", "--relative", "--cached", "--name-only", "--no-renames", "-z", "HEAD", "--", "."},
			[]string{"diff", "--relative", "--name-only", "--no-renames", "-z", "--", "."},
			[]string{"ls-files", "--others", "--exclude-standard", "-z", "--", "."})
	}
	for _, args := range parts {
		files, err := git(root, args...)
		if err != nil {
			fail(err)
		}
		if files != "" {
			s.Files = append(s.Files, strings.Split(strings.TrimSuffix(files, "\x00"), "\x00")...)
		}
	}
	slices.Sort(s.Files)
	s.Files = slices.Compact(s.Files)
	s.Reason = ""
}

// Runtime reads do not appear in go list. Keep the mapping with the project.
// A named check must pass whenever its package is selected, even in full CI.
func (s *state) readers(dirs map[string]string, tests map[string]bool, owners map[string][]string) {
	data, err := os.ReadFile("scripts/testscope.json")
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		fail(err)
	}
	var readers map[string][]struct{ Dir, Test string }
	if err := json.Unmarshal(data, &readers, json.RejectUnknownMembers(true)); err != nil {
		fail(err)
	}
	s.Required = make(map[string][]string)
	for file, group := range readers {
		for _, reader := range group {
			p := dirs[reader.Dir]
			if !tests[p] || reader.Test == "" || file == "" || filepath.Clean(file) != file || !filepath.IsLocal(file) {
				fail("invalid reader in scripts/testscope.json: ", file, " ", reader)
			}
			owners[file] = append(owners[file], p)
			if !slices.Contains(s.Required[p], reader.Test) {
				s.Required[p] = append(s.Required[p], reader.Test)
				slices.Sort(s.Required[p])
			}
		}
	}
}

// Include test-only imports and embedded assets. Never infer ownership of
// an unknown input from a directory prefix alone.
func (s *state) selectPackages() {
	out, err := exec.Command("go", "list", "-race", "-json", "./...").Output()
	if err != nil {
		fail(err)
	}
	dec := jsontext.NewDecoder(bytes.NewReader(out))
	wd, err := os.Getwd()
	if err != nil {
		fail(err)
	}
	owners := map[string][]string{}
	dirs := map[string]string{}
	users := map[string][]string{}
	tests := map[string]bool{}
	for {
		var p pkg
		err = json.UnmarshalDecode(dec, &p)
		if err == io.EOF {
			break
		}
		if err != nil {
			fail(err)
		}
		dir, err := filepath.Rel(wd, p.Dir)
		if err != nil {
			fail(err)
		}
		dirs[dir] = p.ImportPath
		tests[p.ImportPath] = len(p.TestGoFiles)+len(p.XTestGoFiles) > 0
		for _, deps := range [][]string{p.Imports, p.TestImports, p.XTestImports} {
			for _, dep := range deps {
				users[dep] = append(users[dep], p.ImportPath)
			}
		}
		for _, files := range [][]string{p.GoFiles, p.CgoFiles, p.TestGoFiles, p.XTestGoFiles, p.EmbedFiles, p.TestEmbedFiles, p.XTestEmbedFiles} {
			for _, file := range files {
				file = filepath.Join(dir, file)
				owners[file] = append(owners[file], p.ImportPath)
			}
		}
	}
	s.readers(dirs, tests, owners)
	var queue []string
	if s.Reason == "" {
		for _, f := range s.Files {
			// A runtime reader cannot narrow a build or selector change.
			switch filepath.Base(f) {
			case "go.mod", "go.sum", "go.work", "go.work.sum", "Makefile", "testscope.go", "testscope.json":
				s.Reason = "build or selector change: " + f
			}
			for _, risk := range []string{"auth", "session", "security", "migrat", "permission", "credential", "secret", "password", "token"} {
				if strings.Contains(strings.ToLower(f), risk) {
					s.Reason = "sensitive change: " + f
					break
				}
			}
			if s.Reason != "" {
				break
			}
			if len(owners[f]) == 0 {
				s.Reason = "unmapped or shared input: " + f
				break
			}
			queue = append(queue, owners[f]...)
		}
	}
	if s.Reason != "" {
		for p, hasTests := range tests {
			if hasTests {
				s.Packages = append(s.Packages, p)
			}
		}
		slices.Sort(s.Packages)
		return
	}
	if len(queue) == 0 {
		return
	}
	// Root tests often check package boundaries and files read at runtime.
	if tests[dirs["."]] {
		queue = append(queue, dirs["."])
	}
	seen := map[string]bool{}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if seen[p] {
			continue
		}
		seen[p] = true
		if tests[p] {
			s.Packages = append(s.Packages, p)
		}
		queue = append(queue, users[p]...)
	}
	slices.Sort(s.Packages)
	if len(s.Packages) == 0 {
		s.Reason = "no tests mapped to changed code"
		for p, hasTests := range tests {
			if hasTests {
				s.Packages = append(s.Packages, p)
			}
		}
		slices.Sort(s.Packages)
	}
}

// An example without an Output comment is a compile check. Verify the
// source before accepting a package with no runnable tests. A skipped
// test or an example that promises output must still fail the gate.
func examplesOnly(name string) bool {
	out, err := exec.Command("go", "list", "-race", "-json", name).Output()
	var p pkg
	if err != nil || json.Unmarshal(out, &p) != nil {
		return false
	}
	files := append(p.TestGoFiles, p.XTestGoFiles...)
	if len(files) == 0 {
		return false
	}
	for _, file := range files {
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(p.Dir, file), nil, parser.ParseComments)
		if err != nil {
			return false
		}
		examples := doc.Examples(f)
		if len(examples) == 0 {
			return false
		}
		for _, example := range examples {
			if example.Output != "" || example.EmptyOutput {
				return false
			}
		}
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && (strings.HasPrefix(fn.Name.Name, "Test") || strings.HasPrefix(fn.Name.Name, "Fuzz")) {
				return false
			}
		}
	}
	return true
}

func (s state) run() {
	packages := s.Packages
	if s.Reason != "" {
		packages = []string{"./..."}
	}
	if len(packages) == 0 {
		return
	}
	cmd := exec.Command("go", append([]string{"test", "-race", "-shuffle=on", "-json"}, packages...)...)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		fail(err)
	}
	if err := cmd.Start(); err != nil {
		fail(err)
	}
	passed := map[string]map[string]bool{}
	dec := jsontext.NewDecoder(out)
	for {
		var event struct{ Action, Package, Test, Output string }
		err := json.UnmarshalDecode(dec, &event)
		if err == io.EOF {
			break
		}
		if err != nil {
			fail(err)
		}
		if event.Action == "pass" && event.Test != "" {
			if passed[event.Package] == nil {
				passed[event.Package] = make(map[string]bool)
			}
			passed[event.Package][event.Test] = true
		}
		if event.Action == "output" && !strings.HasPrefix(event.Output, "=== ") && !strings.HasPrefix(event.Output, "--- PASS:") {
			fmt.Print(event.Output)
		}
	}
	if err := cmd.Wait(); err != nil {
		fail(err)
	}
	for _, p := range s.Packages {
		for _, test := range s.Required[p] {
			if !passed[p][test] {
				fail("No passing match for", p, test)
			}
		}
		if len(passed[p]) == 0 {
			if examplesOnly(p) {
				fmt.Println("Compile-only examples", p)
				continue
			}
			fail("No passing test in ", p)
		}
	}
}

func fail(message ...any) {
	fmt.Fprintln(os.Stderr, message...)
	os.Exit(1)
}

func main() {

	if len(os.Args) == 4 && os.Args[1] == "record" {
		root := os.Getenv("TEST_REPO")
		head, err := git(root, "rev-parse", "HEAD")
		if err != nil || head != os.Args[2] {
			fail("checkout changed")
		}
		data, err := os.ReadFile(os.Args[3])
		var done state
		if err != nil || json.Unmarshal(data, &done) != nil || done.Head != head {
			fail("incomplete test result")
		}
		name, err := recordPath(root)
		if err != nil {
			fail(err)
		}
		if err := os.WriteFile(name, data, 0600); err != nil {
			fail(err)
		}
		return
	}
	if len(os.Args) != 2 {
		fail("use plan or test")
	}
	root := os.Getenv("TEST_REPO")
	work := root == ""
	if work {
		root = "."
	}
	head, _ := git(root, "rev-parse", "--verify", "HEAD")
	if !work && (head == "" || head != os.Getenv("TEST_HEAD")) {
		fail("checkout changed")
	}
	settings, err := exec.Command("go", "env", "-json", "GOVERSION", "GOARCH", "GOOS", "GOFLAGS", "CGO_ENABLED", "GOEXPERIMENT", "GOWORK",
		"GOAMD64", "GOARM64", "GOPPC64", "GORISCV64", "GOARM", "GO386", "GOMIPS", "GOMIPS64", "GOWASM").Output()
	if err != nil {
		fail(err)
	}
	s := state{Head: head, Toolchain: fmt.Sprintf("%x", sha256.Sum256(settings))}
	if os.Getenv("TEST_SCOPE") == "ci-full" {
		s.Reason = "explicit full run"
	} else {
		s.changes(root, work)
	}
	s.selectPackages()
	fmt.Printf("Base %s  Head %s\nChanged %q\n", s.Base, s.Head, s.Files)
	if s.Reason != "" {
		fmt.Println("Full suite:", s.Reason)
	} else if len(s.Packages) == 0 {
		fmt.Println("No changed test inputs. Other gates still run.")
	} else {
		fmt.Printf("Packages and consumers %q\n", s.Packages)
	}
	for _, p := range s.Packages {
		if names := s.Required[p]; len(names) != 0 {
			fmt.Printf("Required tests in %s %q\n", p, names)
		}
	}
	if os.Args[1] == "plan" {
		return
	}
	if os.Args[1] != "test" {
		fail("unknown action")
	}
	start := time.Now()
	s.run()
	s.Seconds = time.Since(start).Seconds()
	if !work {
		data, err := json.Marshal(s)
		if err != nil {
			fail(err)
		}
		if err := os.WriteFile(os.Getenv("TEST_RESULT"), data, 0600); err != nil {
			fail(err)
		}
	}
	fmt.Printf("Tests passed in %.2fs\n", s.Seconds)
}
