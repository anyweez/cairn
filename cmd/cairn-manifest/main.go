// Command cairn-manifest writes a module's spec to a committed YAML file:
// every rule, every codec type stored in the ledger with its JSON shape, and
// every fsm table. A review then reads changes to the spec as a diff of that
// file rather than hunting for them in code.
//
//	cairn-manifest [-dir root] [-o spec.manifest.yaml] [-base old.yaml] [packages]
//
// Rules and tables are package-level variables, read from every file
// including tests. Codecs are codec.Register calls outside test files, since
// only production code writes to the ledger.
//
// The manifest does not depend on the host's platform: a file a build
// constraint excludes is read in a build that includes it, and a file no build
// includes is an error naming the file and the constraint. A stored type whose
// shape resolves through a type declared once per platform has two shapes and
// no build to say which one is recorded, so it is an error naming the type and
// the declarations. A file that shares
// no build with the package beside it -- a generator behind //go:build ignore,
// a tools file in a package of its own -- is read with that package hidden,
// since the go command never builds the two together. A file that build reads
// but that does not type-check under it is an error carrying the loader's
// message naming the file, not a shape read from partial type information. The
// search tries the builds that read most of a file's package first, and stops
// after a bounded number of loads: when it stops early it reports that, rather
// than the file being in no build.
//
// With -base, the manifest is also compared with an earlier one, and the
// command fails if a stored type changed in a way that breaks reading what is
// already in the ledger: removed, moved back a version, reshaped without a
// version bump, bumped without an upcaster, or no longer registered or upcast
// in a build that already stored its entries.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/build/constraint"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

func main() {
	dir := flag.String("dir", ".", "the module to read")
	out := flag.String("o", "spec.manifest.yaml", "the manifest to write, relative to -dir unless absolute; - for stdout")
	base := flag.String("base", "", "an earlier manifest (YAML, or the JSON of older versions), relative to the current directory, to check codec changes against")
	flag.Parse()
	patterns := flag.Args()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	if err := run(*dir, *out, *base, patterns); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(dir, out, base string, patterns []string) error {
	m, err := Extract(dir, patterns...)
	if err != nil {
		return err
	}
	data, err := encode(m)
	if err != nil {
		return err
	}
	// Read and check the base before writing anything: -o defaults to
	// spec.manifest.yaml in -dir, so a local run that checks the committed
	// manifest names the same file for both. Writing first makes this run
	// compare the manifest with the copy it just produced, and a failed check
	// replaces the base it rejected, so the next run compares the manifest
	// with itself and passes.
	if base != "" {
		raw, err := os.ReadFile(base)
		if err != nil {
			return err
		}
		old, err := readBase(base, raw)
		if err != nil {
			return err
		}
		if problems := Incompatible(old, m); len(problems) > 0 {
			var b bytes.Buffer
			fmt.Fprintf(&b, "stored types changed incompatibly since %s:", base)
			for _, p := range problems {
				fmt.Fprintf(&b, "\n  %s", p)
			}
			return fmt.Errorf("%s", b.String())
		}
	}
	if out == "-" {
		_, err = os.Stdout.Write(data)
		return err
	}
	// An absolute -o names the file on its own. Joining it onto -dir would
	// re-root it there -- filepath.Join("/repo", "/tmp/out.yaml") is
	// "/repo/tmp/out.yaml" -- and write a file the caller did not name.
	if !filepath.IsAbs(out) {
		out = filepath.Join(dir, out)
	}
	return writeFile(out, data)
}

// readBase decodes a -base manifest, refusing a file that is not a manifest at
// all. A write that stopped part-way leaves an empty file, a comment-only
// document, or a manifest cut before its codecs section, and each of those
// decodes without error as a manifest that lists no stored types. Incompatible
// would then check nothing, so the codecs key -- which encode always writes,
// even for an empty list -- is what separates a manifest from a damaged one.
// A base from before the switch to YAML is a JSON object with the same keys.
func readBase(base string, raw []byte) (*Manifest, error) {
	var fields map[string]yaml.Node
	if err := yaml.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("reading %s: %w", base, err)
	}
	// An explicit null is the other shape a truncation leaves after the key.
	codecs, ok := fields["codecs"]
	if !ok || (codecs.Kind == yaml.ScalarNode && codecs.Tag == "!!null") {
		return nil, fmt.Errorf("reading %s: not a manifest: no codecs section", base)
	}
	var old Manifest
	if err := yaml.Unmarshal(raw, &old); err != nil {
		return nil, fmt.Errorf("reading %s: %w", base, err)
	}
	return &old, nil
}

// writeFile replaces path with data so a reader sees either the previous file
// or the new one, and a write that fails or is interrupted leaves the previous
// file unchanged. Staging in the destination's own directory keeps the rename
// on one filesystem; the temporary file is removed unless the rename succeeds.
func writeFile(path string, data []byte) (err error) {
	mode := os.FileMode(0o644)
	if info, statErr := os.Stat(path); statErr == nil {
		// os.WriteFile leaves an existing file's mode alone when it truncates it.
		mode = info.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".cairn-manifest-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() {
		tmp.Close()
		if err != nil {
			os.Remove(name)
		}
	}()
	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Chmod(mode); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

const header = "# Generated by cmd/cairn-manifest. Do not edit: run\n#   go -C cmd/cairn-manifest run . -dir ../..\n"

func encode(m *Manifest) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(header)
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	err := enc.Close()
	return b.Bytes(), err
}

// Incompatible lists the codec changes from old to m that would break reading
// entries already stored under old.
func Incompatible(old, m *Manifest) []string {
	now := map[string]Codec{}
	byName := map[string][]Codec{}
	// sumsNow is the sums this manifest still declares. A codec name missing
	// from a sum that is still here has left it, which is a move; one missing
	// from a sum that is gone was re-spelled, which is not.
	sumsNow := map[string]bool{}
	for _, c := range m.Codecs {
		now[c.key()] = c
		byName[c.Name] = append(byName[c.Name], c)
		sumsNow[c.Sum] = true
	}
	base := map[string]bool{}
	baseSums := map[string]bool{}
	for _, c := range old.Codecs {
		base[c.key()] = true
		baseSums[c.Sum] = true
	}
	// renamedInto records, for each old sum this manifest no longer declares,
	// the sums its codecs would be paired with by name. A rename carries every
	// codec of the old sum into one new sum; a rename that also moves a codec
	// spreads them over more than one, and then no new sum's codec decodes
	// what the old one stored. The target is decided for the sum as a whole
	// because a codec on its own looks exactly like a renamed one.
	renamedInto := map[string]map[string]bool{}
	for _, was := range old.Codecs {
		if _, ok := now[was.key()]; ok || sumsNow[was.Sum] {
			continue
		}
		same := byName[was.Name]
		if len(same) != 1 || base[same[0].key()] {
			continue
		}
		if renamedInto[was.Sum] == nil {
			renamedInto[was.Sum] = map[string]bool{}
		}
		renamedInto[was.Sum][same[0].Sum] = true
	}
	splitReported := map[string]bool{}
	var problems []string
	for _, was := range old.Codecs {
		c, ok := now[was.key()]
		if !ok {
			// A stored entry is keyed by its codec name, so a sum this
			// manifest spells differently still describes the same stored
			// type. A base manifest written before the runtime's rendering
			// of a type expression was corrected names the sum the old way,
			// and comparing the two spellings as keys would report every
			// entry it stored as removed. Codec names are unique only within
			// a sum, so the candidate has to be one the base does not list
			// under its own spelling: one that it does has already matched an
			// old entry, and pairing this one with it would hide a removal.
			//
			// That reading only holds while the sum the base named is gone
			// from this manifest. A codec that left a sum still declared here
			// moved into another one, and the entries it stored were decoded
			// through the codec of the sum it left, which no longer has the
			// name, so they can't be read.
			//
			// A sum that is gone was renamed only if every codec of it landed
			// in one sum the base did not declare. If they were split across
			// several, or folded into a sum the base already declared, then the
			// sum the entries were stored through is gone and no re-spelling
			// replaced it, so they can't be read either -- renamedInto says
			// which sums its codecs went to.
			same := byName[was.Name]
			candidate := len(same) == 1 && !base[same[0].key()]
			switch {
			case candidate && sumsNow[was.Sum]:
				problems = append(problems, fmt.Sprintf("%s moved from sum %s to %s, so the codec it left can no longer decode the entries it stored", was.Name, was.Sum, same[0].Sum))
				continue
			case candidate && (len(renamedInto[was.Sum]) > 1 || baseSums[same[0].Sum]):
				if !splitReported[was.Sum] {
					splitReported[was.Sum] = true
					problems = append(problems, describeBrokenRename(was.Sum, same[0].Sum, renamedInto[was.Sum], old.Codecs))
				}
				continue
			case candidate:
				c, ok = same[0], true
			}
		}
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("%s (%s) was removed; entries already stored with it can't be decoded", was.Name, was.Sum))
			continue
		case c.Version < was.Version:
			problems = append(problems, fmt.Sprintf("%s went back from version %d to %d", c.Name, was.Version, c.Version))
			continue
		case c.Version == was.Version && !compatibleFields(was.Fields, c.Fields):
			problems = append(problems, fmt.Sprintf("%s changed shape without a version bump (still version %d)", c.Name, c.Version))
		}
		// A build that no longer registers the codec cannot decode the entries
		// it stored, even though the module-wide list still names them.
		if !covers(c.Build, was.Build) {
			problems = append(problems, fmt.Sprintf("%s (%s) moved out of a build that stored it: its registration went from %s to %s, so entries already stored by a build that lost it can't be decoded", c.Name, c.Sum, describeBuild(was.Build), describeBuild(c.Build)))
		}
		// Entries may be stored at any version the base could read, so each
		// needs its path to the current version: the base's upcasters, and one
		// from every version since.
		needed := slices.Clone(was.Upcasts)
		for v := was.Version; v < c.Version; v++ {
			needed = append(needed, v)
		}
		slices.Sort(needed)
		for _, v := range slices.Compact(needed) {
			if !slices.Contains(c.Upcasts, v) {
				problems = append(problems, fmt.Sprintf("%s is version %d but has no upcaster from version %d", c.Name, c.Version, v))
				continue
			}
			// An upcaster is how an entry stored at v stays readable, so it has
			// to serve every build that can hold one: the builds the base
			// registered it in, or -- for one the bump adds -- the builds the
			// base registered the codec in.
			wasBuild, had := was.upcastBuild(v)
			if !had {
				wasBuild = was.Build
			}
			if nowBuild, _ := c.upcastBuild(v); !covers(nowBuild, wasBuild) {
				problems = append(problems, fmt.Sprintf("%s is version %d but its upcaster from version %d is registered only in %s, so entries already stored at version %d by a build that lost it can't be decoded", c.Name, c.Version, v, describeBuild(nowBuild), v))
			}
		}
	}
	return problems
}

// describeBrokenRename names the codecs stranded when the sum they were stored
// through is gone and no re-spelling replaced it: a rename whose codecs were
// split across several sums, or a sum folded into one the base already
// declared. Either way no new sum's codec holds every entry the old one
// decoded.
func describeBrokenRename(sum, target string, into map[string]bool, codecs []Codec) string {
	var names []string
	for _, c := range codecs {
		if c.Sum == sum {
			names = append(names, c.Name)
		}
	}
	slices.Sort(names)
	if len(into) == 1 {
		return fmt.Sprintf("sum %s is gone and its codecs were moved into %s, a sum the base already declares, so the codec the entries were stored through can no longer decode them: %s", sum, target, strings.Join(names, ", "))
	}
	sums := make([]string, 0, len(into))
	for s := range into {
		sums = append(sums, s)
	}
	slices.Sort(sums)
	return fmt.Sprintf("sum %s was renamed, but its codecs were split across %s, so the codec the entries were stored through can no longer decode them: %s", sum, strings.Join(sums, ", "), strings.Join(names, ", "))
}

// describeBuild names a build constraint in a -base message; an empty one
// selects every build.
func describeBuild(build string) string {
	if build == "" {
		return "every build"
	}
	return "builds where " + build
}

// maxCoverTags bounds the free tags covers enumerates both ways for each real
// build. Past it the search is too large to decide exactly, and the two
// constraints must match.
const maxCoverTags = 12

// covers reports whether the builds now selects include every build was
// selects, so a registration or upcaster a build had before is still there. An
// empty constraint selects every build.
//
// It asks the question one real GOOS/GOARCH pair at a time, because the tags a
// build satisfies are not free to vary: GOOS=android also satisfies linux,
// GOOS=ios darwin, GOOS=illumos solaris, and a unix-like GOOS satisfies unix.
// Only the tags none of those decide are enumerated both ways.
func covers(now, was string) bool {
	switch {
	case now == was:
		return true
	case was == "":
		return false // every build had it, and now is narrower
	case now == "":
		return true
	}
	oldExpr, err := parseBuild(was)
	if err != nil {
		return false
	}
	newExpr, err := parseBuild(now)
	if err != nil {
		return false
	}
	goosTags, goarchTags := knownPlatformTags()
	var free []string
	for _, tag := range constraintTags(oldExpr, newExpr) {
		if !goosTags[tag] && !goarchTags[tag] && tag != "unix" {
			free = append(free, tag)
		}
	}
	if len(free) > maxCoverTags {
		return false
	}
	for _, pair := range platformPairs() {
		for bits := 0; bits < 1<<len(free); bits++ {
			set := buildTags(pair[0], pair[1])
			for i, tag := range free {
				set[tag] = bits&(1<<i) != 0
			}
			selects := func(tag string) bool { return set[tag] }
			if oldExpr.Eval(selects) && !newExpr.Eval(selects) {
				return false
			}
		}
	}
	return true
}

// buildsOverlap reports whether some build selects both a and b, which is what
// makes two registrations a duplicate rather than one written once per
// platform. A build selects both exactly when it selects a but not the builds b
// excludes, so this is the complement of covers asked whether a's builds are
// all outside b. An empty constraint selects every build, and a constraint the
// search cannot parse is treated as overlapping: refusing a module is
// recoverable, merging a real duplicate is not.
func buildsOverlap(a, b string) bool {
	return !covers("!("+b+")", a)
}

// constraintTags lists every tag the expressions name, sorted so covers'
// search is deterministic.
func constraintTags(exprs ...constraint.Expr) []string {
	seen := map[string]bool{}
	var walk func(constraint.Expr)
	walk = func(e constraint.Expr) {
		switch e := e.(type) {
		case *constraint.TagExpr:
			seen[e.Tag] = true
		case *constraint.NotExpr:
			walk(e.X)
		case *constraint.AndExpr:
			walk(e.X)
			walk(e.Y)
		case *constraint.OrExpr:
			walk(e.X)
			walk(e.Y)
		}
	}
	for _, e := range exprs {
		walk(e)
	}
	tags := make([]string, 0, len(seen))
	for tag := range seen {
		tags = append(tags, tag)
	}
	slices.Sort(tags)
	return tags
}

// sameFields compares shapes by field, not by order: decoding matches JSON
// keys by name, so moving a field changes nothing that is stored. A struct
// nested in a field is rendered inline in the one string for that field, so
// this must hold at every depth: canonicalFields sorts the members of each
// nested struct before the two lists are compared.
func sameFields(a, b []string) bool {
	a, b = canonicalFields(a), canonicalFields(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// compatibleFields is sameFields for a manifest compared with an earlier one:
// it also accepts an integer map key widened to a type that can decode every
// key the old one could write. encoding/json writes an integer key as its
// decimal form, so map[int]int and map[int64]int store the same object and an
// entry read through the narrower key decodes unchanged through the wider one.
// The render keeps the key's Go type, because that type is the domain of keys
// the field can read; the compatibility is a property of the two domains, not
// of the text, and it is decided here rather than by making every integer
// spelling render alike, which would hide a narrowing.
func compatibleFields(a, b []string) bool {
	if sameFields(a, b) {
		return true
	}
	return compatibleFieldList(canonicalFields(a), canonicalFields(b))
}

// compatibleFieldList compares two canonical field lists by name rather than by
// position. Widening a map key changes an entry's text, which can move it past
// a sibling whose name sorts between the two spellings, so sorting both lists
// by text could pair one field with another. A field's name is unique in the
// object it encodes, so each old entry is matched with the new entry that has
// the same prefix. An entry the parser cannot split is matched only by its full
// text.
func compatibleFieldList(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	used := make([]bool, len(b))
	for _, ae := range a {
		aPrefix, aShape, aOK := splitCanonicalField(ae)
		matched := false
		for j, be := range b {
			if used[j] {
				continue
			}
			if !aOK {
				if ae == be {
					used[j], matched = true, true
					break
				}
				continue
			}
			bPrefix, bShape, bOK := splitCanonicalField(be)
			if bOK && aPrefix == bPrefix && compatibleShape(aShape, bShape) {
				used[j], matched = true, true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// splitCanonicalField splits a canonical "name: shape" entry at the first ": "
// whose remainder is a whole shape, the same separator canonicalEntry uses. The
// name is left exactly as rendered because a JSON name may hold the same
// punctuation as a shape.
func splitCanonicalField(entry string) (prefix, shape string, ok bool) {
	for i := 0; i+2 <= len(entry); i++ {
		if entry[i] != ':' || entry[i+1] != ' ' {
			continue
		}
		if shape, ok := canonicalShapeRange(entry, i+2, len(entry)); ok {
			return entry[:i+2], shape, true
		}
	}
	return "", "", false
}

// compatibleShape compares two canonical rendered shapes, allowing an integer
// map key to widen. It is the comparison counterpart of canonicalShapeRange:
// both shapes are parsed the same way, so a JSON name is never mistaken for a
// type, and only the key inside a map[...] may differ and still be compatible.
func compatibleShape(a, b string) bool {
	if a == b {
		return true
	}
	switch {
	case strings.HasPrefix(a, "*") && strings.HasPrefix(b, "*"):
		return compatibleShape(a[1:], b[1:])
	case strings.HasPrefix(a, "[]") && strings.HasPrefix(b, "[]"):
		return compatibleShape(a[2:], b[2:])
	case strings.HasPrefix(a, "["):
		aPrefix, aElem, aOK := splitArrayShape(a)
		bPrefix, bElem, bOK := splitArrayShape(b)
		return aOK && bOK && aPrefix == bPrefix && compatibleShape(aElem, bElem)
	case strings.HasPrefix(a, "map["):
		aKey, aValue, aOK := splitMapShape(a)
		bKey, bValue, bOK := splitMapShape(b)
		return aOK && bOK && compatibleMapKey(aKey, bKey) && compatibleShape(aValue, bValue)
	case strings.HasPrefix(a, "string("):
		aInner, aOK := unwrapStringShape(a)
		bInner, bOK := unwrapStringShape(b)
		return aOK && bOK && compatibleShape(aInner, bInner)
	case strings.HasPrefix(a, "{") && strings.HasPrefix(b, "{"):
		if !strings.HasSuffix(a, "}") || !strings.HasSuffix(b, "}") {
			return false
		}
		aMembers, aOK := canonicalMembers(a[1 : len(a)-1])
		bMembers, bOK := canonicalMembers(b[1 : len(b)-1])
		if !aOK || !bOK {
			return false
		}
		return compatibleFieldList(aMembers, bMembers)
	}
	return false
}

// splitArrayShape splits a rendered fixed-size array, "[N]ELEM", at its closing
// bracket. The length is part of the wire shape, so the caller compares the
// prefixes as text.
func splitArrayShape(shape string) (prefix, elem string, ok bool) {
	i := 1
	for i < len(shape) && shape[i] >= '0' && shape[i] <= '9' {
		i++
	}
	if i == 1 || i >= len(shape) || shape[i] != ']' {
		return "", "", false
	}
	elem, ok = canonicalShapeRange(shape, i+1, len(shape))
	if !ok {
		return "", "", false
	}
	return shape[:i+1], elem, true
}

// splitMapShape splits "map[KEY]ELEM" at the bracket that leaves both a whole
// key and a whole value, so a generic key type's own brackets stay part of the
// key.
func splitMapShape(shape string) (key, value string, ok bool) {
	if !strings.HasPrefix(shape, "map[") {
		return "", "", false
	}
	for i := len("map["); i < len(shape); i++ {
		if shape[i] != ']' {
			continue
		}
		key, keyOK := canonicalShapeRange(shape, len("map["), i)
		value, valueOK := canonicalShapeRange(shape, i+1, len(shape))
		if keyOK && valueOK {
			return key, value, true
		}
	}
	return "", "", false
}

// unwrapStringShape returns the shape inside the renderer's "string(...)"
// wrapper for a type that writes itself as text.
func unwrapStringShape(shape string) (inner string, ok bool) {
	if !strings.HasPrefix(shape, "string(") || !strings.HasSuffix(shape, ")") {
		return "", false
	}
	return canonicalShapeRange(shape, len("string("), len(shape)-1)
}

// compatibleMapKey reports whether a field keyed by the old type can be read
// through the new one. A string-kind key has already been rendered as "string"
// whatever its Go type, and a key that marshals itself keeps its type name, so
// only the plain integer domains are related here. Widening holds when the old
// domain fits the new one and the signedness is the same: a stored "-1" no
// longer decodes into an unsigned key, and a stored key beyond int64 no longer
// decodes into a signed one. int and uint are at least 32 bits and may be 64,
// so as a source their domain is 64 bits and as a destination they only
// guarantee 32; that is what makes int -> int64 safe and int64 -> int not.
func compatibleMapKey(a, b string) bool {
	if a == b {
		return true
	}
	aDomain, aOK := integerKeyDomain(a)
	bDomain, bOK := integerKeyDomain(b)
	return aOK && bOK && aDomain.signed == bDomain.signed && aDomain.max <= bDomain.min
}

type keyDomain struct {
	signed   bool
	min, max int // bits guaranteed when read, and needed when written
}

func integerKeyDomain(key string) (keyDomain, bool) {
	signed := func(min, max int) (keyDomain, bool) { return keyDomain{signed: true, min: min, max: max}, true }
	unsigned := func(min, max int) (keyDomain, bool) { return keyDomain{min: min, max: max}, true }
	switch key {
	case "int":
		return signed(32, 64)
	case "int8":
		return signed(8, 8)
	case "int16":
		return signed(16, 16)
	case "int32", "rune":
		return signed(32, 32)
	case "int64":
		return signed(64, 64)
	case "uint", "uintptr":
		return unsigned(32, 64)
	case "uint8", "byte":
		return unsigned(8, 8)
	case "uint16":
		return unsigned(16, 16)
	case "uint32":
		return unsigned(32, 32)
	case "uint64":
		return unsigned(64, 64)
	}
	return keyDomain{}, false
}

// canonicalFields sorts the members of every struct in each rendered shape, so
// two manifests written by different field orders compare equal.
func canonicalFields(fields []string) []string {
	out := make([]string, len(fields))
	for i, f := range fields {
		out[i] = canonicalShape(f)
	}
	return out
}

// canonicalShape returns a rendered field entry with the members of every
// struct it holds sorted, so reordering a nested struct's fields leaves it
// unchanged. An entry is "name: shape", and a JSON name may legally hold "{",
// "[", "(", their closers or even ": " (see isValidTag), so the name cannot be
// found by balancing brackets across it. Instead the shape is parsed as a
// shape, and the first ": " whose remainder is a whole shape is the separator:
// a ": " in the name is followed by more of the name before the real shape.
func canonicalShape(entry string) string {
	if c, ok := canonicalEntry(entry); ok {
		return c
	}
	// A rendering the shaper does not produce, such as one already canonicalised
	// by hand. Compare it as it is rather than risk folding two different shapes.
	return entry
}

// canonicalEntry canonicalises "name: shape", leaving the name and any omission
// marker exactly as they were rendered. It takes the first ": " whose remainder
// is a complete shape. A later ": " can only be inside the shape, where it
// leaves an unmatched closer behind it, unless the name itself holds "{": then
// the earlier split folds the rest of the name and the real shape into one
// struct's only member. Every struct in the real shape is still sorted there,
// just one level deeper.
func canonicalEntry(entry string) (string, bool) {
	for i := 0; i+2 <= len(entry); i++ {
		if entry[i] != ':' || entry[i+1] != ' ' {
			continue
		}
		if shape, ok := canonicalShapeRange(entry, i+2, len(entry)); ok {
			return entry[:i+2] + shape, true
		}
	}
	return "", false
}

// canonicalShapeRange parses the shape in s[start:end] and returns it with the
// members of every struct sorted. The range is the whole shape, which is what
// lets a struct's closing brace be known without balancing brackets through the
// names it holds.
func canonicalShapeRange(s string, start, end int) (string, bool) {
	if start >= end {
		return "", false
	}
	shape := s[start:end]
	switch {
	case shape[0] == '*':
		inner, ok := canonicalShapeRange(s, start+1, end)
		if !ok {
			return "", false
		}
		return "*" + inner, true
	case strings.HasPrefix(shape, "[]"):
		inner, ok := canonicalShapeRange(s, start+2, end)
		if !ok {
			return "", false
		}
		return "[]" + inner, true
	case shape[0] == '[':
		i := start + 1
		for i < end && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i == start+1 || i >= end || s[i] != ']' {
			return "", false
		}
		inner, ok := canonicalShapeRange(s, i+1, end)
		if !ok {
			return "", false
		}
		return s[start:i+1] + inner, true
	case strings.HasPrefix(shape, "map["):
		for i := start + 4; i < end; i++ {
			if s[i] != ']' {
				continue
			}
			key, keyOK := canonicalShapeRange(s, start+4, i)
			value, valueOK := canonicalShapeRange(s, i+1, end)
			if keyOK && valueOK {
				return "map[" + key + "]" + value, true
			}
		}
		return "", false
	case strings.HasPrefix(shape, "string("):
		if s[end-1] != ')' {
			return "", false
		}
		inner, ok := canonicalShapeRange(s, start+7, end-1)
		if !ok {
			return "", false
		}
		return "string(" + inner + ")", true
	case shape[0] == '{':
		if s[end-1] != '}' {
			return "", false
		}
		members, ok := canonicalMembers(s[start+1 : end-1])
		if !ok {
			return "", false
		}
		slices.Sort(members)
		return "{" + strings.Join(members, ", ") + "}", true
	default:
		if !bareShape(s, start, end) {
			return "", false
		}
		return shape, true
	}
}

// canonicalMembers canonicalises a struct's rendered body, one member at a
// time, from the right. A JSON name cannot hold a comma, so the last comma that
// leaves both a complete member and a complete body before it separates the
// last member. Commas inside that member's shape leave the parent's closing
// bracket at the end of the suffix, which no single shape balances, and a comma
// inside its omission marker leaves a prefix that is not a complete member. The
// space the shaper writes after a comma is not part of the next name, though a
// name that begins with a space keeps it.
func canonicalMembers(body string) ([]string, bool) {
	for i := len(body) - 1; i >= 0; i-- {
		if body[i] != ',' {
			continue
		}
		rest := body[i+1:]
		if strings.HasPrefix(rest, " ") {
			rest = rest[1:]
		}
		member, ok := canonicalEntry(rest)
		if !ok {
			continue
		}
		before, ok := canonicalMembers(body[:i])
		if !ok {
			continue
		}
		return append(before, member), true
	}
	member, ok := canonicalEntry(body)
	if !ok {
		return nil, false
	}
	return []string{member}, true
}

// bareShape reports whether s[start:end] is a rendered shape with no struct of
// its own to sort: a basic name, a named type, or a function, channel or
// generic type. Its brackets balance, so a comma or colon at the top level means
// the range is not one shape but a fragment of a wider rendering.
func bareShape(s string, start, end int) bool {
	depth := 0
	for i := start; i < end; i++ {
		switch s[i] {
		case '{', '[', '(':
			depth++
		case '}', ']', ')':
			if depth == 0 {
				return false
			}
			depth--
		case ',', ':':
			if depth == 0 {
				return false
			}
		}
	}
	return depth == 0
}
