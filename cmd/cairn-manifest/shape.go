package main

import (
	"cmp"
	"fmt"
	"go/types"
	"reflect"
	"slices"
	"strings"
	"unicode"
)

// fields renders the JSON shape of a registered type, one entry per field, as
// encoding/json writes it. A type that isn't a struct is one entry, "=".
//
// A field's omission options are marked after its name with "?" and the
// options the tag carries: "a?" for omitempty, "a?zero" for omitzero, and
// "a?empty,zero" for both. They are three different wire formats, because
// encoding/json's omitempty omits a value that is empty in the old sense and
// never omits a zero struct, while omitzero omits anything IsZero or
// reflect.Value.IsZero reports zero. Naming omitempty "a?" rather than
// "a?empty" means a manifest written before omitzero was told apart compares
// equal for every field that has not changed. A name that itself contains "?"
// is escaped by doubling it, so a literal "?" never starts the marker.
//
// An omitzero field whose type has an IsZero() bool method is marked
// "a?zero,iszero", or "a?empty,zero,iszero" with both options, because the
// method decides omission before reflect.Value.IsZero does: adding or removing
// it changes what encoding/json writes for the same value while the tag stays
// the same. What the method returns is not part of the render, so editing its
// body leaves the shape equal. A manifest written before the method was
// recorded has no marker for it, so -base reports such a field once as
// reshaped at the same version: the render cannot tell a type that lost the
// method from one whose manifest predates it.
//
// codec.Encode marshals the registered value itself, which is not
// addressable, so a marshaler with a pointer receiver on that type is not
// used and its fields are what is stored.
func fields(t types.Type) []string {
	f, _ := shapeFields(t)
	return f
}

// typeKey names a declared type as the manifest compares it across builds: its
// package path and the name it is declared under. Two declarations with the
// same key are one type to the program and to the manifest, so a stored shape
// can only resolve through one of them.
//
// It is a shape concept rather than a manifest one because the render is what
// decides which declarations a stored type depends on.
type typeKey struct{ pkg, name string }

// shapeFields renders t's JSON shape and names every declared type the render
// resolved through, so the extractor can tell which declarations that shape
// depends on. A type whose render ends at an opaque marshaler contributes
// nothing beyond itself: its fields are not written, so they cannot change the
// stored shape.
func shapeFields(t types.Type) ([]string, map[typeKey]bool) {
	s := &shaper{active: map[types.Type]bool{}, refs: map[typeKey]bool{}}
	// The registered type's own declaration decides its shape, whichever
	// branch below renders it.
	s.ref(t)
	if _, ok := t.Underlying().(*types.Struct); ok && !s.opaque(t, false) {
		return s.structFields(t, false), s.refs
	}
	return []string{"=: " + s.shape(t, false)}, s.refs
}

type shaper struct {
	// active holds the named types being rendered, so a recursive type ends
	// at its name instead of looping.
	active map[types.Type]bool
	// refs is where the declared types a render resolves through are
	// recorded. It is nil in a shaper built only to render.
	refs map[typeKey]bool
}

// ref records that the render depends on t's declaration, if t has one.
func (s *shaper) ref(t types.Type) {
	if s.refs == nil {
		return
	}
	if named, ok := types.Unalias(t).(*types.Named); ok && named.Obj().Pkg() != nil {
		s.refs[typeKey{pkg: named.Obj().Pkg().Path(), name: named.Obj().Name()}] = true
	}
}

// shape renders a type as JSON sees it: a named string type is a string, a
// struct is its fields, and a type that marshals itself is its name. addr
// says whether encoding/json reaches the value addressably (behind a pointer
// or in a slice), which decides whether pointer-receiver marshalers apply.
func (s *shaper) shape(t types.Type, addr bool) string {
	// An alias denotes the same type as its target, and Go models `type A = T`
	// as a *types.Alias rather than the *types.Named that every guard below
	// (and TypeString) understands. Resolve it first so an alias cannot slip
	// past the recursion guard.
	t = types.Unalias(t)
	s.ref(t)
	// encoding/json special-cases json.Number, writing it as a bare number
	// rather than the quoted string its underlying kind would suggest. It is
	// the only basic kind it rewrites this way, so a change between
	// json.Number and string is a wire change the manifest must show.
	if isNamed(t, "encoding/json", "Number") {
		return "number"
	}
	if s.opaque(t, addr) {
		return types.TypeString(t, nil)
	}
	if named, ok := t.(*types.Named); ok {
		if s.active[named] {
			return types.TypeString(t, nil)
		}
		s.active[named] = true
		defer delete(s.active, named)
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Name()
	case *types.Pointer:
		return "*" + s.shape(u.Elem(), true)
	case *types.Slice:
		// encoding/json applies the byte-slice base64 special case only when
		// the element type does not choose its own encoding. A named byte
		// type with MarshalJSON or MarshalText is written as its marshaled
		// value, so a slice of it is an array, not base64.
		if b, ok := u.Elem().Underlying().(*types.Basic); ok && b.Kind() == types.Byte && !s.opaque(u.Elem(), true) {
			return "bytes" // base64
		}
		return "[]" + s.shape(u.Elem(), true)
	case *types.Array:
		return fmt.Sprintf("[%d]%s", u.Len(), s.shape(u.Elem(), addr))
	case *types.Map:
		// encoding/json writes a string-kind map key as the string itself
		// (resolveKeyName returns it before any MarshalText is consulted),
		// so a key type with its own marshaler — json.Number among them —
		// still writes plain strings. Render the key as the kind it writes,
		// not as the key type's name, or a change to the key type looks
		// like a wire break that never happens.
		//
		// An integer key is left as its Go type because that names the
		// domain of keys the field can read. The decimal text both types
		// write does not say whether the old domain fits the new one, so
		// -base decides that from the two types (compatibleMapKey);
		// rendering every integer spelling alike would hide a narrowing.
		key := s.shape(u.Key(), false)
		if b, ok := types.Unalias(u.Key()).Underlying().(*types.Basic); ok && b.Kind() == types.String {
			key = "string"
		}
		return "map[" + key + "]" + s.shape(u.Elem(), false)
	case *types.Struct:
		// The walk below keys its visited set on the named type, so pass t
		// rather than the bare struct: a recursive embedded pointer back to
		// this type must be recognised as one type and skipped, the way
		// encoding/json visits it once.
		return "{" + strings.Join(s.structFields(t, addr), ", ") + "}"
	case *types.Interface:
		return "any"
	}
	return types.TypeString(t, nil)
}

// opaque reports whether t chooses its own JSON (time.Time, json.RawMessage),
// so its fields say nothing about what is stored. A marshaler with a pointer
// receiver counts only where the value is addressable.
//
// A method is only a marshaler if it has the signature encoding/json requires:
// no arguments and ([]byte, error) results. A method of the right name but the
// wrong signature is not used by encoding/json, which writes the fields
// instead, so calling the type opaque would hide a field-shape change from the
// -base comparison.
func (s *shaper) opaque(t types.Type, addr bool) bool {
	candidates := []types.Type{t}
	if addr {
		candidates = append(candidates, types.NewPointer(t))
	}
	for _, typ := range candidates {
		for _, name := range []string{"MarshalJSON", "MarshalText"} {
			obj, _, _ := types.LookupFieldOrMethod(typ, false, nil, name)
			fn, isFunc := obj.(*types.Func)
			if !isFunc {
				continue
			}
			if sig, ok := fn.Type().(*types.Signature); ok && isMarshalerSignature(sig) {
				return true
			}
		}
	}
	return false
}

// isZeroer reports whether t makes encoding/json's omitzero use an IsZero
// method rather than reflect.Value.IsZero. The method may be declared on t or
// on its pointer type: encoding/json boxes an unaddressable value to call a
// pointer-receiver IsZero, so whether the field is written addressably does not
// decide it. The signature must be the one encoding/json's isZeroer interface
// requires, or the method is not consulted and the fields are written as
// reflect sees them.
func isZeroer(t types.Type) bool {
	t = types.Unalias(t)
	for _, typ := range []types.Type{t, types.NewPointer(t)} {
		obj, _, _ := types.LookupFieldOrMethod(typ, false, nil, "IsZero")
		fn, ok := obj.(*types.Func)
		if !ok {
			continue
		}
		if sig, ok := fn.Type().(*types.Signature); ok && isIsZeroSignature(sig) {
			return true
		}
	}
	return false
}

// isIsZeroSignature reports whether sig satisfies encoding/json's isZeroer:
// no parameters and exactly one bool result.
func isIsZeroSignature(sig *types.Signature) bool {
	return sig.Params().Len() == 0 && sig.Results().Len() == 1 &&
		types.Identical(sig.Results().At(0).Type(), types.Typ[types.Bool])
}

// isMarshalerSignature reports whether sig satisfies json.Marshaler or
// encoding.TextMarshaler: no parameters and exactly ([]byte, error) results.
// The byte slice must be []byte itself; a named slice such as json.RawMessage
// does not satisfy the interface, and encoding/json writes the fields instead.
func isMarshalerSignature(sig *types.Signature) bool {
	if sig.Params().Len() != 0 || sig.Results().Len() != 2 {
		return false
	}
	if !types.Identical(sig.Results().At(0).Type(), types.NewSlice(types.Typ[types.Byte])) {
		return false
	}
	return types.Identical(sig.Results().At(1).Type(), types.Universe.Lookup("error").Type())
}

// jsonField is one field encoding/json may write, before name dominance
// removes the shadowed ones.
type jsonField struct {
	name   string // the JSON key
	index  []int  // path from the root struct: its depth and output order
	tagged bool   // the JSON tag named it, which breaks a depth tie
	entry  string // "name: shape", with the omission marker in name
}

// structFields follows encoding/json: exported fields only, renamed or
// skipped by their json tag, with untagged embedded structs flattened. A JSON
// name reachable through more than one field is resolved as encoding/json
// resolves it: the shallowest field wins, a tagged field beats an untagged one
// at the same depth, and a remaining tie drops the name. It is a breadth-first
// walk so each field's depth is known, mirroring encoding/json's typeFields.
//
// The visited set is what ends the walk on a type that embeds a pointer to
// itself: encoding/json visits such a type once and skips the embedded field on
// every later visit, and keying the set on the resolved type does the same.
func (s *shaper) structFields(t types.Type, addr bool) []string {
	type queued struct {
		typ   types.Type // a struct reachable by embedding
		index []int      // path from the root struct
		addr  bool       // whether encoding/json reaches its fields addressably
	}

	current := []queued{}
	// The root of the walk carries the caller's addressability, so a direct
	// field of an addressable struct is shaped as encoding/json reaches it.
	next := []queued{{typ: t, addr: addr}}
	// count is how many times a type was queued at the current depth. A type
	// reachable twice contributes its fields twice, which is what makes
	// encoding/json drop an ambiguous name rather than pick one.
	var count, nextCount map[types.Type]int
	visited := map[types.Type]bool{}
	var cands []jsonField

	for len(next) > 0 {
		current, next = next, current[:0]
		count, nextCount = nextCount, map[types.Type]int{}
		for _, q := range current {
			if visited[q.typ] {
				continue
			}
			visited[q.typ] = true
			// An embedded struct is flattened into its outer type rather than
			// rendered as itself, so record it here: its declaration is what
			// decides which fields the outer type holds.
			s.ref(q.typ)
			st, ok := q.typ.Underlying().(*types.Struct)
			if !ok {
				continue
			}
			for i := range st.NumFields() {
				f := st.Field(i)
				name, opts, hasOpts := strings.Cut(reflect.StructTag(st.Tag(i)).Get("json"), ",")
				if name == "-" && !hasOpts {
					continue
				}
				// encoding/json discards a tag name outside the tag alphabet and
				// silently falls back to the Go field name. Mirror that here, so
				// the manifest records the key encoding/json actually writes.
				if !isValidTag(name) {
					name = ""
				}
				tagged := name != ""

				index := make([]int, len(q.index)+1)
				copy(index, q.index)
				index[len(q.index)] = i

				// Resolve an alias to its target before the flattening guard
				// below looks for a struct, tests the opaque marshaler, or keys
				// the walk by type: `type A = T` embeds T's fields, and an alias
				// and its target must be one type or a recursive alias expands
				// forever as two.
				typ, inner := types.Unalias(f.Type()), q.addr
				if ptr, ok := typ.(*types.Pointer); ok {
					typ, inner = types.Unalias(ptr.Elem()), true
				}
				// encoding/json flattens an untagged embedded struct
				// regardless of the embedded type's own marshaler: its
				// typeFields never consults one. Only the outer type's method
				// set decides whether the fields are written at all, and that
				// is decided before structFields runs — which is exactly where
				// it matters, since a promotion that is not ambiguous makes
				// the outer type opaque and never reaches here. When two
				// embedded marshalers collide the promoted methods cancel and
				// encoding/json writes the embedded fields, flattened.
				if f.Embedded() && name == "" {
					if _, ok := typ.Underlying().(*types.Struct); ok {
						nextCount[typ]++
						if nextCount[typ] == 1 {
							next = append(next, queued{typ: typ, index: index, addr: inner})
						}
						continue
					}
				}
				if !f.Exported() {
					// encoding/json ignores unexported fields, but keeps an
					// anonymous field whose type is a struct; such a field
					// reaches here only when its tag names it (an untagged
					// embedded struct was flattened above), and encoding/json
					// marshals it as a named object. Test the resolved type
					// above rather than f.Type(), so `type A = *T` is seen as
					// the struct encoding/json's reflect sees: an alias is a
					// *types.Alias whose underlying type is a pointer, not the
					// *types.Pointer a field's declaration spells.
					if _, ok := typ.Underlying().(*types.Struct); !ok || !f.Embedded() || name == "" {
						continue
					}
				}
				display := name
				if display == "" {
					display = f.Name()
				}
				// "?" after the name starts the omission marker, but "?" is
				// also a legal JSON key character, so a field tagged
				// `json:"a?"` would render exactly like `json:"a,omitempty"`:
				// different wire formats, one manifest entry. Double a literal
				// "?" in the rendered entry so the marker is the only single
				// "?"; the dominance key stays the raw JSON name encoding/json
				// compares.
				entry := strings.ReplaceAll(display, "?", "??")
				// Name the options, because omitempty and omitzero omit
				// different values: a switch between them changes what
				// encoding/json writes, and one "?" for "may be absent" would
				// make that switch invisible to -base. The bare "?" keeps
				// meaning omitempty alone, so manifests written before the two
				// were told apart still compare equal for unchanged fields.
				empty, zero := hasOption(opts, "omitempty"), hasOption(opts, "omitzero")
				switch {
				case empty && zero:
					entry += "?empty,zero"
				case zero:
					entry += "?zero"
				case empty:
					entry += "?"
				}
				if zero && isZeroer(f.Type()) {
					// encoding/json asks the field type for IsZero before
					// falling back to reflect.Value.IsZero, so whether the
					// method exists is part of the wire format: adding or
					// removing it changes what is written for the same value
					// while the tag stays the same.
					entry += ",iszero"
				}
				shape := s.shape(f.Type(), q.addr)
				// encoding/json only wraps a value in a string when the
				// primitive encoders run; a field whose type marshals itself is
				// written by its marshaler and the option is ignored. The same
				// addressability the shape was read with decides that, so a
				// pointer-receiver marshaler in an addressable position counts.
				if hasOption(opts, "string") && quotable(f.Type()) && !s.opaque(types.Unalias(f.Type()), q.addr) {
					shape = "string(" + shape + ")" // written inside a JSON string
				}
				c := jsonField{name: display, index: index, tagged: tagged, entry: entry + ": " + shape}
				cands = append(cands, c)
				if count[q.typ] > 1 {
					// The name is reachable twice at this depth, so give the
					// dominance pass two entries and let it drop the tie.
					cands = append(cands, c)
				}
			}
		}
	}

	slices.SortFunc(cands, func(a, b jsonField) int {
		if c := strings.Compare(a.name, b.name); c != 0 {
			return c
		}
		if c := cmp.Compare(len(a.index), len(b.index)); c != 0 {
			return c
		}
		if a.tagged != b.tagged {
			if a.tagged {
				return -1
			}
			return 1
		}
		return slices.Compare(a.index, b.index)
	})

	out := cands[:0]
	for advance, i := 0, 0; i < len(cands); i += advance {
		name := cands[i].name
		for advance = 1; i+advance < len(cands) && cands[i+advance].name == name; advance++ {
		}
		if advance == 1 {
			out = append(out, cands[i])
			continue
		}
		if dominant, ok := dominantField(cands[i : i+advance]); ok {
			out = append(out, dominant)
		}
	}
	cands = out

	slices.SortFunc(cands, func(a, b jsonField) int { return slices.Compare(a.index, b.index) })
	fields := make([]string, len(cands))
	for i, c := range cands {
		fields[i] = c.entry
	}
	return fields
}

// dominantField picks the one field of a name that survives Go's embedding
// rules, modified by JSON tags. The candidates are sorted by depth and then by
// tag presence, so the first is the shallowest. Two at the same depth, both
// tagged or both untagged, are ambiguous and none survives.
func dominantField(fields []jsonField) (jsonField, bool) {
	if len(fields) > 1 && len(fields[0].index) == len(fields[1].index) && fields[0].tagged == fields[1].tagged {
		return jsonField{}, false
	}
	return fields[0], true
}

// isValidTag reports whether s may name a JSON field. It mirrors
// encoding/json's isValidTag: letters, digits and a fixed set of punctuation.
// A name containing a quote, a backslash or a control character is rejected
// and encoding/json falls back to the Go field name.
func isValidTag(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		switch {
		case strings.ContainsRune("!#$%&()*+-./:;<=>?@[]^_{|}~ ", c):
			// Backslash and quote are reserved; other punctuation is allowed.
		case !unicode.IsLetter(c) && !unicode.IsDigit(c):
			return false
		}
	}
	return true
}

func hasOption(opts, name string) bool {
	return strings.Contains(","+opts+",", ","+name+",")
}

// quotable reports whether the json ",string" option applies to a field of
// type t: a string, number or bool, or an unnamed pointer to one. Aliases are
// resolved first, because `type P = *int` is a *types.Alias whose underlying
// type is a pointer, not the *types.Pointer that reflect erases it to.
func quotable(t types.Type) bool {
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&(types.IsBoolean|types.IsNumeric|types.IsString) != 0
}
