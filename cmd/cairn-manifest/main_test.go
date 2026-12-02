package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestExtractReadsEverything(t *testing.T) {
	m, err := Extract("testdata/good", "./...")
	if err != nil {
		t.Fatal(err)
	}

	var ids []string
	for _, r := range m.Rules {
		ids = append(ids, r.ID+" "+r.Kind+" "+r.Status)
	}
	want := []string{"G1 can proposed", "G2 never established", "G3 never established"}
	if !slices.Equal(ids, want) {
		t.Errorf("rules: got %v, want %v (package-level only, test files included)", ids, want)
	}

	if len(m.Codecs) != 1 {
		t.Fatalf("codecs: got %+v, want only good.published (test registrations are fixtures)", m.Codecs)
	}
	c := m.Codecs[0]
	if c.Name != "good.published" || c.Version != 3 || c.Sum != "example.com/good.Event" || !slices.Equal(c.Upcasts, []int{1, 2}) {
		t.Errorf("codec: %+v", c)
	}
	wantFields := []string{
		"by: string",                             // embedded struct, flattened
		"title: string",                          //
		"body: bytes",                            // []byte is base64
		"tags?: map[string]int",                  // omitempty
		"at: time.Time",                          // marshals itself
		"raw: encoding/json.RawMessage",          //
		"chain: {next?: *example.com/good.Node}", // recursion stops at the name
		"status: string",                         // a named string is a string
		"-: string",                              // json:"-," names the field "-"
		"Untagged: int",                          //
		"extra?zero: map[string]string",          // omitzero
		"count: string(int)",                     // ,string writes the number inside a string
		"labels: []string",                       // ,string applies only to scalars
		"inline: {a: int}",                       // not addressable: the pointer marshaler is unused
		"behind: *example.com/good.PtrMarshal",   // behind a pointer it marshals itself
		"many: []example.com/good.PtrMarshal",    // slice elements are addressable
		"nested: {n: int}",                       // embedded unexported struct, tagged, so marshaled as a named object
	}
	if !slices.Equal(c.Fields, wantFields) {
		t.Errorf("fields:\n got %q\nwant %q", c.Fields, wantFields)
	}

	if len(m.Tables) != 1 || m.Tables[0].Name != "example.com/good.Lifecycle" {
		t.Fatalf("tables: %+v", m.Tables)
	}
	edges := m.Tables[0].Edges
	if len(edges) != 2 || edges[0] != (Edge{From: "draft", On: "publish", To: "published"}) {
		t.Errorf("edges are sorted and use constant values: %+v", edges)
	}
}

// A type that embeds a pointer to itself is legal Go and encoding/json
// marshals it, but the shape walk recurses through the embedded field without
// the guard shape() keeps for named fields, so the tool loops until the stack
// overflows.
func TestExtractHandlesRecursiveEmbeddedPointer(t *testing.T) {
	m, err := Extract("testdata/recurse", "./...")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Codecs) != 1 {
		t.Fatalf("codecs: %+v", m.Codecs)
	}
	// encoding/json visits the type once and skips the recursive embedded
	// pointer, so the stored shape is just v.
	if got, want := m.Codecs[0].Fields, []string{"v: int"}; !slices.Equal(got, want) {
		t.Errorf("fields: got %q, want %q", got, want)
	}
}

// A named field that points back to its own type is not an embedded-flatten
// recursion: encoding/json renders the field once and ends the type at its
// name. The embedded-walk guard must leave this rendering alone.
func TestExtractKeepsNamedSelfReference(t *testing.T) {
	m, err := Extract("testdata/namedrecurse", "./...")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Codecs) != 1 {
		t.Fatalf("codecs: %+v", m.Codecs)
	}
	want := []string{"v: int", "next: *{v: int, next: *example.com/namedrecurse.T}"}
	if got := m.Codecs[0].Fields; !slices.Equal(got, want) {
		t.Errorf("fields: got %q, want %q", got, want)
	}
}

// Go models `type A = T` as a *types.Alias, which is not a *types.Named, so a
// self-reference through an alias used to slip past the recursion guard and
// overflow the stack. The alias denotes T, so the shape is T's.
func TestExtractHandlesAliasedSelfReference(t *testing.T) {
	m, err := Extract("testdata/aliasrecurse", "./...")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Codecs) != 1 {
		t.Fatalf("codecs: %+v", m.Codecs)
	}
	want := []string{"v: int", "next: *{v: int, next: *example.com/aliasrecurse.Node}"}
	if got := m.Codecs[0].Fields; !slices.Equal(got, want) {
		t.Errorf("fields: got %q, want %q", got, want)
	}
}

// The same alias in an untagged embedded field: `type Node struct { *A; V
// int }` with `A = Node`. encoding/json flattens the embedded pointer once and
// skips it thereafter, so the shape is just v.
func TestExtractHandlesEmbeddedAlias(t *testing.T) {
	m, err := Extract("testdata/embedalias", "./...")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Codecs) != 1 {
		t.Fatalf("codecs: %+v", m.Codecs)
	}
	if got, want := m.Codecs[0].Fields, []string{"v: int"}; !slices.Equal(got, want) {
		t.Errorf("fields: got %q, want %q", got, want)
	}
}

// A self-embedding type reached as an ordinary field flattens its embedded
// pointer once, not once per enclosing struct. encoding/json writes the field
// as {"v":...}, so the shape is {v: int}, not {v: int, v: int}.
func TestExtractHandlesNestedSelfEmbedding(t *testing.T) {
	m, err := Extract("testdata/nestedembed", "./...")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Codecs) != 1 {
		t.Fatalf("codecs: %+v", m.Codecs)
	}
	if got, want := m.Codecs[0].Fields, []string{"n: {v: int}"}; !slices.Equal(got, want) {
		t.Errorf("fields: got %q, want %q", got, want)
	}

	// The reported shape is the one encoding/json writes for the same type.
	type node struct {
		*node
		V int `json:"v"`
	}
	type outer struct {
		N node `json:"n"`
	}
	got, err := json.Marshal(outer{N: node{V: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"n":{"v":1}}`; string(got) != want {
		t.Errorf("encoding/json: got %s, want %s", got, want)
	}
}

func TestExtractRefusesToGuess(t *testing.T) {
	_, err := Extract("testdata/bad", "./...")
	if err == nil {
		t.Fatal("non-constant declarations must be refused")
	}
	for _, want := range []string{
		"bad.go:14: rule Dynamic: Statement is not a constant",
		"bad.go:18: rule ID B2 is also declared at bad.go:16",
		"bad.go:20: rule Copied must be a spec.Rule literal",
		"bad.go:24: table Spread must list its edges, not pass a slice",
		"bad.go:34: codec.Register[example.com/bad.Ping]: the name and version must be constants",
		"bad.go:35: upcaster for missing, which is not registered in example.com/bad.Msg",
		"bad.go:38: rule Positional must name its fields",
		"bad.go:42: table Indirect must be built by a direct fsm.New call",
		"bad.go:46: table NonConstEdge: To is not a constant",
		"bad.go:51: pong is also registered at bad.go:50",
		"bad.go:52: Upcast: the name and version must be constants",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
	if n := strings.Count(err.Error(), "\n") + 1; n != 11 {
		t.Errorf("got %d errors, want 11:\n%v", n, err)
	}
}

// A registration repeated in files one build includes together is a duplicate
// even when the second file is also constrained: every linux/amd64 build sees
// both calls.
func TestExtractRefusesCodecRegisteredInBuildsOneBuildSelects(t *testing.T) {
	dir := codecBuildModule(t, codecBuildEvents+codecBuildCreated, map[string]string{
		"linux.go": registerOnlyInBuild("linux", "Created", 1),
		"amd64.go": registerOnlyInBuild("linux && amd64", "Created", 1),
	})
	_, err := Extract(dir, "./...")
	if err == nil {
		t.Fatal("a codec registered in two files one build includes together must be refused")
	}
	for _, want := range []string{"builds.created", "is also registered at", "linux.go", "amd64.go"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
}

// Two calls no build includes together are one registration only when they say
// the same thing. A different version, type or field shape is refused naming
// both files and the disagreement, rather than folded into one entry.
func TestExtractRefusesCodecRegistrationsThatDisagree(t *testing.T) {
	path := "Path string `json:\"path\"`"
	for _, tc := range []struct {
		name           string
		linux, windows string
		want           []string
	}{
		{
			"version",
			registerInBuild("linux", "Created", path, 1),
			registerInBuild("windows", "Created", path, 2),
			[]string{"version 1", "version 2"},
		},
		{
			"type",
			registerInBuild("linux", "Created", path, 1),
			registerInBuild("windows", "Published", path, 1),
			[]string{"example.com/builds.Created", "example.com/builds.Published", "type "},
		},
		{
			"field shape",
			registerInBuild("linux", "Created", path, 1),
			registerInBuild("windows", "Created", "Name string `json:\"name\"`", 1),
			[]string{"fields [", "path: string", "name: string"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := codecBuildModule(t, codecBuildEvents, map[string]string{"linux.go": tc.linux, "windows.go": tc.windows})
			_, err := Extract(dir, "./...")
			if err == nil {
				t.Fatal("codec registrations that disagree under one name must be refused")
			}
			for _, want := range append([]string{"builds.created", "linux.go", "windows.go", "disagree"}, tc.want...) {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("missing %q in:\n%v", want, err)
				}
			}
		})
	}
}

// codecBuildModule writes a module whose shared file is events, with the given
// platform files registering into it.
func codecBuildModule(t *testing.T, events string, files map[string]string) string {
	t.Helper()
	files["events.go"] = events
	return writeModule(t, `module example.com/builds

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, files)
}

const codecBuildEvents = `package builds

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

func Codecs() *codec.Codec[Event] { return codecs }

var codecs = codec.New[Event]()
`

const codecBuildCreated = `
type Created struct {
	Path string ` + "`json:\"path\"`" + `
}

func (Created) isEvent() {}
`

// registerOnlyInBuild writes a file selecting build that registers an existing
// type under one name.
func registerOnlyInBuild(build, typ string, version int) string {
	return fmt.Sprintf(`//go:build %s

package builds

import "github.com/anyweez/cairn/codec"

func init() {
	codec.Register[%s, Event](Codecs(), "builds.created", %d)
}
`, build, typ, version)
}

// registerInBuild writes a file selecting build that registers typ under one
// name.
func registerInBuild(build, typ, fields string, version int) string {
	return fmt.Sprintf(`//go:build %s

package builds

import "github.com/anyweez/cairn/codec"

type %s struct {
	%s
}

func (%s) isEvent() {}

func init() {
	codec.Register[%s, Event](Codecs(), "builds.created", %d)
}
`, build, typ, fields, typ, typ, version)
}

// A registration reached through a generic helper writes the helper's type
// parameter, whose JSON shape is its constraint ("=: any"), so every
// instantiation of the helper looked alike and -base missed a wire change to the
// type the caller supplies. The extractor states what is stored or refuses, so
// the parameter must be an error rather than a recorded shape.
func TestExtractRefusesGenericRegistrations(t *testing.T) {
	_, err := Extract("testdata/genericregister", "./...")
	if err == nil {
		t.Fatal("a registration through a type parameter must be refused, not recorded as its constraint")
	}
	for _, want := range []string{
		"genericregister.go:18: codec.Register[V]: V is a type parameter, so the stored shape comes from the caller's type argument, not V",
		"genericregister.go:22: codec.Register[example.com/genericregister.Event]: T is a type parameter, so the codec a stored entry names comes from the caller's type argument, not T",
		"genericregister.go:26: Upcast: T is a type parameter, so the codec this upcaster belongs to comes from the caller's type argument, not T",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
	if n := strings.Count(err.Error(), "\n") + 1; n != 3 {
		t.Errorf("got %d errors, want 3:\n%v", n, err)
	}
}

// Generics that do not choose what is stored are ordinary code: the module must
// load, and a concrete registration records its shape as before.
func TestExtractReadsAModuleThatUsesGenericsElsewhere(t *testing.T) {
	m, err := Extract("testdata/genericok", "./...")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Codecs) != 1 {
		t.Fatalf("codecs: %+v", m.Codecs)
	}
	c := m.Codecs[0]
	if c.Sum != "example.com/genericok.Msg" || c.Type != "example.com/genericok.Event" || !slices.Equal(c.Fields, []string{"v: int"}) {
		t.Errorf("codec: %+v", c)
	}
}

// A module whose packages go list refuses to load. It is the state a module is
// in right after someone adds an import and before `go mod tidy`, and x/tools
// reports it as zero packages and a nil error -- which reads as a module that
// declares nothing, so the tool wrote an empty manifest and exited 0. The
// fixture declares a table and a rule, so an empty manifest says the load read
// nothing rather than that the module has nothing to say.
func TestExtractRefusesALoadThatReadNothing(t *testing.T) {
	_, err := Extract("testdata/unloadable", "./...")
	if err == nil {
		t.Fatal("a load that read no packages must be an error, not an empty manifest")
	}
	if !strings.Contains(err.Error(), "updates to go.mod needed") {
		t.Errorf("the loader's own message must be reported, got: %v", err)
	}

	// go list succeeds here and reports no packages, so there is no loader
	// message to pass on; the tool still must not call the module empty.
	_, err = Extract("testdata/nopackages", "./...")
	if err == nil || !strings.Contains(err.Error(), "no packages match ./...") {
		t.Errorf("a module with no packages must be an error, got: %v", err)
	}
}

// A rule whose literal names an alias of spec.Rule is legal Go. It must be
// read like any other rule rather than crashing the extractor on a type
// assertion that assumes the literal's type is a *types.Named.
func TestExtractReadsARuleWrittenWithAnAliasedLiteral(t *testing.T) {
	m, err := Extract("testdata/alias", "./...")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Rules) != 1 || m.Rules[0].ID != "A1" || m.Rules[0].Kind != "never" {
		t.Fatalf("rules: %+v", m.Rules)
	}
}

// A module whose import no required module provides. go list records the
// diagnosis in the package's DepsErrors, which go/packages keeps unexported, so
// the load reports only the type checker's "invalid package name". The go
// command names the fix -- `go get go.yaml.in/yaml/v3` -- and so must the tool.
// The module with the package required but no go.sum entry is the same shape
// with a different go list message, pinned by
// TestQAAnUntidyModuleReportsTheGoCommandDiagnosis.
func TestExtractRefusesAnImportNoRequiredModuleProvides(t *testing.T) {
	// go.yaml.in/yaml/v3 is this tool's own dependency, so the module cache
	// already holds it and the fixture needs no network: whether a module is
	// required is decided in go.mod, whatever the proxy would say.
	t.Setenv("GOPROXY", "off")
	dir := writeModule(t, "module example.com/unrequired\n\ngo 1.26.0\n", map[string]string{
		"unrequired.go": `package unrequired

import "go.yaml.in/yaml/v3"

var _ = yaml.Marshal
`,
	})
	_, err := Extract(dir, "./...")
	if err == nil {
		t.Fatal("a module importing a package no module provides was read; want an error")
	}
	if !strings.Contains(err.Error(), "no required module provides package go.yaml.in/yaml/v3") {
		t.Errorf("the error must carry the go command's diagnosis of the missing module, got:\n%v", err)
	}
}

// The committed manifest is what cairn's own code says.
func TestCairnManifestIsCurrent(t *testing.T) {
	m, err := Extract("../..", "./...")
	if err != nil {
		t.Fatal(err)
	}
	got, err := encode(m)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join("../..", "spec.manifest.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatal("spec.manifest.yaml is stale: run go -C cmd/cairn-manifest run . -dir ../..")
	}
}

// The -base path, as the PR check runs it: write the manifest to stdout and
// fail on an incompatible change since the base.
func TestRunChecksTheBase(t *testing.T) {
	m, err := Extract("testdata/good", "./...")
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, data []byte) string {
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}

	same, err := encode(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := run("testdata/good", "-", write("same.yaml", same), []string{"./..."}); err != nil {
		t.Errorf("an unchanged base must pass: %v", err)
	}

	m.Codecs[0].Fields = append(m.Codecs[0].Fields, "gone: int")
	older, err := encode(m)
	if err != nil {
		t.Fatal(err)
	}
	err = run("testdata/good", "-", write("older.yaml", older), []string{"./..."})
	if err == nil || !strings.Contains(err.Error(), "good.published changed shape without a version bump") {
		t.Errorf("a reshaped codec must fail against the base, got %v", err)
	}

	if err := run("testdata/good", "-", write("bad.yaml", []byte("codecs: [")), []string{"./..."}); err == nil {
		t.Error("an unreadable base must fail, not pass")
	}

	// A base branch from before the switch to YAML has the manifest as JSON.
	legacy := `{"rules": [], "tables": [], "codecs": [{"sum": "example.com/good.Event", "name": "good.published",
		"version": 3, "type": "example.com/good.Published_", "upcasts": [1, 2], "fields": ["gone: int"]}]}`
	err = run("testdata/good", "-", write("spec.manifest.json", []byte(legacy)), []string{"./..."})
	if err == nil || !strings.Contains(err.Error(), "good.published changed shape without a version bump") {
		t.Errorf("a JSON base must still be read and checked, got %v", err)
	}
}

// A base that passes is not a reason to skip the write: -o still regenerates
// the manifest it names. Here -o and -base are the same file, the natural
// local invocation, and a compatible base leaves the regenerated manifest in
// place.
func TestRunWritesTheManifestWhenTheBasePasses(t *testing.T) {
	dir := copyGoodFixture(t)
	m, err := Extract(dir, "./...")
	if err != nil {
		t.Fatal(err)
	}
	data, err := encode(m)
	if err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(dir, "spec.manifest.yaml")
	if err := os.WriteFile(manifest, data, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := run(dir, "spec.manifest.yaml", manifest, []string{"./..."}); err != nil {
		t.Fatalf("an unchanged base must pass: %v", err)
	}
	wrote, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatalf("a passing run must still write the manifest: %v", err)
	}
	if string(wrote) != string(data) {
		t.Error("the written manifest is not the one this run generated")
	}
}

// A platform's own file must not read as a removal: the base was written by a
// host that built a different set of files, and the tree is correct on both.
func TestRunChecksTheBaseAcrossPlatforms(t *testing.T) {
	dir := constrainedModule(t)

	t.Setenv("GOOS", "linux")
	if err := run(dir, "linux.yaml", "", []string{"./..."}); err != nil {
		t.Fatalf("writing the base on linux: %v", err)
	}

	t.Setenv("GOOS", "darwin")
	if err := run(dir, "darwin.yaml", filepath.Join(dir, "linux.yaml"), []string{"./..."}); err != nil {
		t.Fatalf("the manifest generated on darwin reports the base's stored types as broken: %v", err)
	}
}

// A stored type, or an upcaster, can move between builds without changing its
// name, version or shape. The whole-module manifest is identical either way, so
// the build membership the extractor records is the only place -base can see
// that a platform lost the code path that reads its entries.
func TestIncompatibleBuildMembership(t *testing.T) {
	codec := func(build string, upcasts []int, upcastBuilds []UpcastBuild) Codec {
		return Codec{Sum: "x.Event", Name: "x.happened", Version: 2, Build: build, Upcasts: upcasts, UpcastBuilds: upcastBuilds}
	}
	for _, tc := range []struct {
		name     string
		old, now Codec
		want     string
	}{
		{"registration unchanged in a constrained build", codec("linux", nil, nil), codec("linux", nil, nil), ""},
		{"registration moved to another platform", codec("linux", nil, nil), codec("!linux", nil, nil), "moved out of a build that stored it"},
		{"registration narrowed to one architecture", codec("linux", nil, nil), codec("linux && amd64", nil, nil), "moved out of a build that stored it"},
		{"registration widened to every build", codec("linux", nil, nil), codec("", nil, nil), ""},
		{"registration widened to everything but windows", codec("linux", nil, nil), codec("!windows", nil, nil), ""},
		{"registration narrowed off an OS it implies", codec("linux", nil, nil), codec("linux && !android", nil, nil), "moved out of a build that stored it"},
		{"registration widened to unix", codec("linux", nil, nil), codec("unix", nil, nil), ""},
		{"registration narrowed behind a free tag", codec("tools", nil, nil), codec("tools && linux", nil, nil), "moved out of a build that stored it"},
		{"registration widened off a free tag", codec("tools && linux", nil, nil), codec("tools", nil, nil), ""},
		{"registration narrowed off darwin's implied OS", codec("darwin", nil, nil), codec("darwin && !ios", nil, nil), "moved out of a build that stored it"},
		{"registration narrowed from every build", codec("", nil, nil), codec("windows", nil, nil), "moved out of a build that stored it"},
		{"upcaster unchanged in a constrained build", codec("", []int{1}, []UpcastBuild{{Version: 1, Build: "linux"}}), codec("", []int{1}, []UpcastBuild{{Version: 1, Build: "linux"}}), ""},
		{"upcaster moved to another platform", codec("", []int{1}, []UpcastBuild{{Version: 1, Build: "linux"}}), codec("", []int{1}, []UpcastBuild{{Version: 1, Build: "windows"}}), "upcaster from version 1 is registered only in"},
		{"one of two upcasters moved", codec("", []int{1, 2}, nil), codec("", []int{1, 2}, []UpcastBuild{{Version: 2, Build: "windows"}}), "upcaster from version 2"},
		{"upcaster widened to every build", codec("", []int{1}, []UpcastBuild{{Version: 1, Build: "windows"}}), codec("", []int{1}, nil), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(Incompatible(&Manifest{Codecs: []Codec{tc.old}}, &Manifest{Codecs: []Codec{tc.now}}), "\n")
			if tc.want == "" && got != "" || !strings.Contains(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIncompatible(t *testing.T) {
	codec := func(version int, fields []string, upcasts ...int) Codec {
		return Codec{Sum: "x.Event", Name: "x.happened", Version: version, Fields: fields, Upcasts: upcasts}
	}
	v1 := []string{"a: string"}
	v2 := []string{"a: string", "b: int"}
	one := func(fields ...string) []Codec { return []Codec{codec(1, fields)} }
	for _, tc := range []struct {
		name     string
		old, now []Codec
		want     string
	}{
		{"unchanged", []Codec{codec(1, v1)}, []Codec{codec(1, v1)}, ""},
		{"added", nil, []Codec{codec(1, v1)}, ""},
		{"bumped with an upcaster", []Codec{codec(1, v1)}, []Codec{codec(2, v2, 1)}, ""},
		{"removed", []Codec{codec(1, v1)}, nil, "x.happened (x.Event) was removed"},
		// A codec that leaves a sum the manifest still declares leaves that
		// sum's codec unable to decode the entries it stored, though the type
		// itself is unchanged. Only a sum gone from the manifest was respelled.
		{"moved to another sum the manifest declares", []Codec{{Sum: "x.Event", Name: "x.happened", Version: 1, Fields: v1}}, []Codec{{Sum: "x.Event", Name: "x.other", Version: 1, Fields: v1}, {Sum: "x.Admin", Name: "x.happened", Version: 1, Fields: v1}}, "moved from sum x.Event to x.Admin"},
		// A rename that also moves one of the old sum's codecs to a second sum
		// leaves no codec holding everything the old one stored. Each codec
		// looks renamed on its own, so the old sum has to be judged whole.
		{"renamed with a codec moved to another sum", []Codec{{Sum: "x.Event", Name: "x.happened", Version: 1, Fields: v1}, {Sum: "x.Event", Name: "x.other", Version: 1, Fields: v1}}, []Codec{{Sum: "x.Admin", Name: "x.other", Version: 1, Fields: v1}, {Sum: "x.Events", Name: "x.happened", Version: 1, Fields: v1}}, "split across"},
		{"renamed into one sum", []Codec{{Sum: "x.Event", Name: "x.happened", Version: 1, Fields: v1}, {Sum: "x.Event", Name: "x.other", Version: 1, Fields: v1}}, []Codec{{Sum: "x.Events", Name: "x.happened", Version: 1, Fields: v1}, {Sum: "x.Events", Name: "x.other", Version: 1, Fields: v1}}, ""},
		// Folding a sum into one the base already declared deletes the sum the
		// entries were stored through; the target sum's presence in the base is
		// what tells it from a rename.
		{"merged into a sum the base declares", []Codec{{Sum: "x.Event", Name: "x.happened", Version: 1, Fields: v1}, {Sum: "x.Admin", Name: "x.other", Version: 1, Fields: v1}}, []Codec{{Sum: "x.Admin", Name: "x.happened", Version: 1, Fields: v1}, {Sum: "x.Admin", Name: "x.other", Version: 1, Fields: v1}}, "a sum the base already declares"},
		{"went back", []Codec{codec(2, v2, 1)}, []Codec{codec(1, v1)}, "went back from version 2 to 1"},
		{"reshaped", []Codec{codec(1, v1)}, []Codec{codec(1, v2)}, "changed shape without a version bump"},
		{"no upcaster", []Codec{codec(1, v1)}, []Codec{codec(3, v2, 2)}, "no upcaster from version 1"},
		{"bumped and reshaped", []Codec{codec(1, v1)}, []Codec{codec(2, v2, 1)}, ""},
		{"fields reordered", []Codec{codec(1, []string{"a: string", "b: int"})}, []Codec{codec(1, []string{"b: int", "a: string"})}, ""},
		{"upcaster dropped", []Codec{codec(2, v2, 1)}, []Codec{codec(2, v2)}, "no upcaster from version 1"},
		{"older upcaster dropped on a bump", []Codec{codec(2, v2, 1)}, []Codec{codec(3, v2, 2)}, "no upcaster from version 1"},

		// A nested struct is one string in its parent's field, so its field
		// order must be ignored the way the outer order already is.
		{"nested fields reordered", one("o: {a: string, b: int}"), one("o: {b: int, a: string}"), ""},
		{"nested fields reordered behind a pointer", one("o: *{a: string, b: int}"), one("o: *{b: int, a: string}"), ""},
		{"nested fields reordered in a slice element", one("o: []{a: string, b: int}"), one("o: []{b: int, a: string}"), ""},
		{"nested fields reordered in a map value", one("o: map[string]{a: string, b: int}"), one("o: map[string]{b: int, a: string}"), ""},
		{"nested fields reordered inside an anonymous struct", one("o: []{i: {a: string, b: int}, j: int}"), one("o: []{i: {b: int, a: string}, j: int}"), ""},
		// encoding/json writes an integer map key as its decimal form, so an
		// old key type's whole domain fitting the new one is not a wire change.
		{"integer map key widened", one("m: map[int]int"), one("m: map[int64]int"), ""},
		{"integer map key widened from int32", one("m: map[int32]int"), one("m: map[int64]int"), ""},
		{"unsigned map key widened", one("m: map[uint]int"), one("m: map[uint64]int"), ""},
		{"nested integer map key widened", one("o: {m: map[int32]int}"), one("o: {m: map[int64]int}"), ""},
		// The other direction makes a stored key undecodable, so it stays a
		// wire change: a narrower integer domain, a signed key read as unsigned,
		// and a key type that gains or loses its own text encoding.
		{"integer map key narrowed", one("m: map[int64]int"), one("m: map[int32]int"), "changed shape without a version bump"},
		{"integer map key narrowed to int", one("m: map[int64]int"), one("m: map[int]int"), "changed shape without a version bump"},
		{"unsigned map key narrowed", one("m: map[uint64]int"), one("m: map[uint]int"), "changed shape without a version bump"},
		{"signed map key made unsigned", one("m: map[int]int"), one("m: map[uint]int"), "changed shape without a version bump"},
		{"unsigned map key made signed", one("m: map[uint64]int"), one("m: map[int64]int"), "changed shape without a version bump"},
		{"integer map key given a marshaler", one("m: map[int]int"), one("m: map[x.Key]int"), "changed shape without a version bump"},
		{"map key loses its marshaler", one("m: map[x.Key]int"), one("m: map[int]int"), "changed shape without a version bump"},
		{"string map key made integer", one("m: map[string]int"), one("m: map[int]int"), "changed shape without a version bump"},
		{"integer map key made string", one("m: map[int]int"), one("m: map[string]int"), "changed shape without a version bump"},
		// A JSON name is not a type: a field may legally be called "map[int]",
		// and renaming it changes the stored object's keys.
		{"JSON field name that looks like a map key", one("o: {map[int]: int}"), one("o: {map[int64]: int}"), "changed shape without a version bump"},
		{"JSON field name with a map-key prefix", one("o: {map[int]x: int}"), one("o: {map[int64]x: int}"), "changed shape without a version bump"},
		// Widening changes an entry's text, so pairing fields by that text could
		// pair a widened field with a different sibling whose name sorts between
		// the two spellings. Fields are paired by name instead.
		{"integer key widened beside a name that sorts between the spellings", one("m: map[int]int", "m: map[int8]: int"), one("m: map[int64]int", "m: map[int8]: int"), ""},
		{"nested integer key widened beside a name that sorts between the spellings", one("o: {m: map[int]int, m: map[int8]: int}"), one("o: {m: map[int64]int, m: map[int8]: int}"), ""},
		// The comma in a function signature does not separate fields.
		{"nested fields reordered beside a function signature", one("o: {f: func(int, string) error, a: string}"), one("o: {a: string, f: func(int, string) error}"), ""},

		// A JSON name may legally hold "{", "[", "(" or even ": " (see
		// isValidTag), and the name is not structure. The walk has to start at the
		// shape rather than at the entry's first "{", or a name's punctuation
		// leaves the members unsorted.
		{"nested fields reordered behind a braced key", one("x{y: {a: string, b: int}"), one("x{y: {b: int, a: string}"), ""},
		{"nested fields reordered behind a bracketed key", one("x[y: {a: string, b: int}"), one("x[y: {b: int, a: string}"), ""},
		{"nested fields reordered behind a parenthesised key", one("x(y: {a: string, b: int}"), one("x(y: {b: int, a: string}"), ""},
		{"nested fields reordered behind a key holding a balanced brace", one("x{y}: {a: string, b: int}"), one("x{y}: {b: int, a: string}"), ""},
		{"nested fields reordered behind a key holding an inner separator", one("x: y: {a: string, b: int}"), one("x: y: {b: int, a: string}"), ""},
		// A nested name holds the same punctuation, and a bracket in one name
		// may be closed by another.
		{"nested fields reordered behind a nested unmatched key", one("o: {x: {a(: int, b: string}, y: bool}"), one("o: {y: bool, x: {b: string, a(: int}}"), ""},
		{"nested fields reordered beside a key holding the matching bracket", one("o: {a(: int, b): string}"), one("o: {b): string, a(: int}"), ""},
		{"nested fields reordered behind a nested inner separator", one("o: {x: y: {a: string, b: int}}"), one("o: {x: y: {b: int, a: string}}"), ""},
		{"nested fields reordered around a key with both omission options", one("o: {a?empty,zero: string, b: int}"), one("o: {b: int, a?empty,zero: string}"), ""},
		// An entry the parser cannot split is compared as text, not rejected for
		// being unparseable: an unchanged type with an unmatched bracket in a
		// JSON name must still pass the base check.
		{"unchanged nested unmatched key", one("meta: {a(: int, b: int}"), one("meta: {a(: int, b: int}"), ""},

		// A real change below the top level is still a wire change.
		{"nested field renamed", one("o: {a: string, b: int}"), one("o: {a: string, c: int}"), "changed shape without a version bump"},
		{"nested field retyped", one("o: {a: string, b: int}"), one("o: {a: string, b: string}"), "changed shape without a version bump"},
		{"nested field added", one("o: {a: string}"), one("o: {a: string, b: int}"), "changed shape without a version bump"},
		{"nested field removed", one("o: {a: string, b: int}"), one("o: {a: string}"), "changed shape without a version bump"},
		{"nested omitempty added", one("o: {a: string}"), one("o: {a?: string}"), "changed shape without a version bump"},
		{"nested omitzero added", one("o: {a: string}"), one("o: {a?zero: string}"), "changed shape without a version bump"},
		// omitempty and omitzero omit different values, so a switch between
		// them is a wire change the -base check must report.
		{"nested omitempty switched to omitzero", one("o: {a?: string}"), one("o: {a?zero: string}"), "changed shape without a version bump"},
		{"nested omitzero added to omitempty", one("o: {a?: string}"), one("o: {a?empty,zero: string}"), "changed shape without a version bump"},
		{"nested string option added", one("o: {a: int}"), one("o: {a: string(int)}"), "changed shape without a version bump"},
		{"nested reorder hides a rename", one("o: {a: string, b: int}"), one("o: {b: int, c: string}"), "changed shape without a version bump"},
		// Starting the walk at the shape must not make a real change behind a
		// name's punctuation invisible.
		{"nested field renamed behind a braced key", one("x{y: {a: string, b: int}"), one("x{y: {a: string, c: int}"), "changed shape without a version bump"},
		{"nested field added behind a braced key", one("x{y: {a: string}"), one("x{y: {a: string, b: int}"), "changed shape without a version bump"},
		{"nested omitempty added behind a braced key", one("x{y: {a: string}"), one("x{y: {a?: string}"), "changed shape without a version bump"},
		{"nested reorder hides a rename behind a braced key", one("x{y: {a: string, b: int}"), one("x{y: {b: int, c: string}"), "changed shape without a version bump"},
		{"nested field renamed behind a nested unmatched key", one("o: {x: {a(: int, b: string}, y: bool}"), one("o: {x: {a(: int, c: string}, y: bool}"), "changed shape without a version bump"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(Incompatible(&Manifest{Codecs: tc.old}, &Manifest{Codecs: tc.now}), "\n")
			if tc.want == "" && got != "" || !strings.Contains(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// A sum the runtime names differently after a rendering fix describes the same
// stored type: entries are keyed by the codec name, which did not change. A
// base manifest written before the fix must not read as a removal.
func TestIncompatibleAcceptsARecorrectedSum(t *testing.T) {
	fields := []string{"a: string"}
	old := &Manifest{Codecs: []Codec{{Sum: "interface{Accept(x int) string}", Name: "x.accepted", Version: 1, Fields: fields}}}
	now := &Manifest{Codecs: []Codec{{Sum: "interface{Accept(int) string}", Name: "x.accepted", Version: 1, Fields: fields}}}
	if problems := Incompatible(old, now); len(problems) > 0 {
		t.Fatalf("Incompatible reports %q for a corrected sum spelling; the stored type is unchanged", problems)
	}
}

// A codec name is unique only within a sum, so two sums can both have stored an
// entry under one name. When the base holds both and the manifest keeps one,
// the fallback for a respelled sum must not pair the dropped entry with the
// survivor that the base already lists: that is a removal, not a renaming.
func TestIncompatibleReportsARemovalBesideARespelledSum(t *testing.T) {
	fields := []string{"a: string"}
	old := &Manifest{Codecs: []Codec{
		{Sum: "x.First", Name: "x.happened", Version: 1, Fields: fields},
		{Sum: "x.Second", Name: "x.happened", Version: 1, Fields: fields},
	}}
	now := &Manifest{Codecs: []Codec{
		{Sum: "x.First", Name: "x.happened", Version: 1, Fields: fields},
	}}
	if got, want := strings.Join(Incompatible(old, now), "\n"), "x.happened (x.Second) was removed"; !strings.Contains(got, want) {
		t.Fatalf("Incompatible reports %q, want %q: the entry the manifest dropped is a removal", got, want)
	}
}
