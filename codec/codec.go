// Package codec gives a sum type — an interface with a closed set of concrete
// types — a stable, versioned JSON encoding.
//
// Every type stored in the ledger is registered under a name that never
// changes and a version that goes up when its shape does. Decoding an old
// version runs it through the upcasters registered for that name, one version
// at a time, so Evolve only ever sees the current shape.
package codec

import (
	"bytes"
	"cmp"
	"encoding"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/anyweez/cairn"
)

// Envelope is one encoded value as the ledger stores it.
type Envelope struct {
	Type    string          `json:"type"`
	Version int             `json:"v"`
	Data    json.RawMessage `json:"data"`
}

// Upcaster rewrites version n of a type's JSON into version n+1.
type Upcaster func(json.RawMessage) (json.RawMessage, error)

type entry struct {
	name    string
	version int
	typ     reflect.Type
	// upcasters[n] rewrites version n to n+1.
	upcasters map[int]Upcaster
}

// Codec encodes and decodes the values of one sum type T.
type Codec[T any] struct {
	byName map[string]*entry
	byType map[reflect.Type]*entry
}

// New returns an empty codec for T.
func New[T any]() *Codec[T] {
	return &Codec[T]{byName: map[string]*entry{}, byType: map[reflect.Type]*entry{}}
}

// Register adds V to c under name, at version (1 for a type that has never
// changed shape). V must implement T. Register panics on a duplicate name or
// type, and on a name the ledger cannot store: registration happens once, at
// startup, and a mistake there is a bug.
func Register[V, T any](c *Codec[T], name string, version int) {
	var zero V
	if _, ok := any(zero).(T); !ok {
		panic(fmt.Sprintf("codec: %T does not implement %s", zero, reflect.TypeFor[T]()))
	}
	if !cairn.StorableText(name) {
		panic(fmt.Sprintf("codec: %q is not valid UTF-8 or contains a NUL, so the ledger cannot store it", name))
	}
	if version < 1 {
		panic(fmt.Sprintf("codec: %s: version must be at least 1", name))
	}
	typ := reflect.TypeFor[V]()
	if _, dup := c.byName[name]; dup {
		panic(fmt.Sprintf("codec: %s registered twice", name))
	}
	if _, dup := c.byType[typ]; dup {
		panic(fmt.Sprintf("codec: %s registered twice", typ))
	}
	e := &entry{name: name, version: version, typ: typ, upcasters: map[int]Upcaster{}}
	c.byName[name] = e
	c.byType[typ] = e
}

// Upcast registers how version from of name becomes version from+1.
func (c *Codec[T]) Upcast(name string, from int, f Upcaster) {
	e, ok := c.byName[name]
	if !ok {
		panic(fmt.Sprintf("codec: upcaster for unregistered type %s", name))
	}
	if from >= e.version {
		panic(fmt.Sprintf("codec: %s is at version %d; an upcaster from %d has nothing to produce", name, e.version, from))
	}
	e.upcasters[from] = f
}

// Encode wraps v in an envelope naming its registered type and version.
//
// It refuses a value carrying text the ledger cannot store rather than
// letting json.Marshal quietly replace it with U+FFFD: a codec that silently
// rewrites a message is one whose entries no longer say what the caller sent.
func (c *Codec[T]) Encode(v T) (Envelope, error) {
	typ := reflect.TypeOf(any(v))
	e, ok := c.byType[typ]
	if !ok {
		return Envelope{}, fmt.Errorf("codec: %v is not registered", typ)
	}
	if err := CheckStorable(v); err != nil {
		return Envelope{}, fmt.Errorf("codec: encoding %s: %w", e.name, err)
	}
	data, err := json.Marshal(v)
	if err != nil {
		return Envelope{}, fmt.Errorf("codec: encoding %s: %w", e.name, err)
	}
	return Envelope{Type: e.name, Version: e.version, Data: data}, nil
}

// NotStorableError names the field of a value the ledger cannot store: text
// jsonb would rewrite or reject, a JSON number outside the range jsonb's
// numeric holds, or a time its JSON encoding cannot carry as the same instant.
// It is returned by Encode and reported by CheckStorable.
type NotStorableError struct {
	Path string
	// Why says what makes the value unstorable, for a value refused for
	// something other than its text. Empty for the text case.
	Why string
}

func (e *NotStorableError) Error() string {
	if e.Why != "" {
		return fmt.Sprintf("%s cannot be stored: %s", e.Path, e.Why)
	}
	return fmt.Sprintf("%s is not valid UTF-8 or contains a NUL, so it cannot be stored", e.Path)
}

// CheckStorable reports whether every value in v can be stored in the ledger
// and read back unchanged. json.Marshal replaces a string that is not valid
// UTF-8 with U+FFFD, and Postgres jsonb cannot represent a NUL, so either
// would silently store text the caller never wrote. A JSON number is checked
// against the range Postgres numeric holds, because jsonb parses a number into
// numeric and the insert would otherwise be the first thing to refuse it. That
// covers a json.Number, which json.Marshal writes as a bare number rather than
// the string its kind suggests, and every number in the bytes a MarshalJSON
// returned; a json.Number in a field whose tag carries the `string` option is
// written inside a JSON string instead, so only its text is checked. A
// time.Time is checked through its JSON encoding, because json.Marshal reports
// a year it cannot write only at encode time and rounds a zone offset with
// seconds in it to the minute without reporting anything, storing an instant
// that was never sent. A time used as a map key is checked through its
// MarshalText round trip instead, because that is how json writes and reads an
// object key. Two distinct keys that write the same object name are refused:
// json.Unmarshal and jsonb both keep one member where the map had two, so the
// entry would hold a map with an entry missing.
//
// It walks the same values json.Marshal does. A type with its own MarshalText
// is checked through the text it returns, because json writes it through its
// own string encoder rather than verbatim. A type with its own MarshalJSON
// decides its own encoding, so the Go value behind it is not inspected; the
// bytes it returns are, because json.Marshal copies them into the entry, where
// jsonb's alphabet is narrower than JSON's, and because a marshaler built on an
// inner json.Marshal reports a byte it could not decode as a replacement
// character rather than failing. A MarshalText or MarshalJSON on
// the pointer to the value counts too wherever json reaches the value
// addressably, which is a slice or array element, or a field of a struct
// behind a pointer. A value that carries a time — a time.Time, a type defined
// over one, a struct embedding one — is held to the instant-survival round
// trip whenever its encoding is time's own RFC 3339, whichever of the two
// marshallers writes it; a type that encodes its time some other way has an
// encoding of its own, and only its text is checked. A type defined over
// time.Time that declares no marshaller of its own is refused instead: it
// inherits none of time.Time's methods, so json.Marshal writes it as an empty
// object and decoding that gives the zero time.
func CheckStorable(v any) error {
	return checkStorable(reflect.ValueOf(v), "value", map[visit]bool{})
}

// visit identifies a pointer, map or slice on the walk's current path, so a
// value that contains itself is not followed forever. json.Marshal rejects a
// cycle when it encodes the value, so the walk may treat one as storable and
// leave the error to Encode's marshal.
type visit struct {
	ptr  uintptr
	kind reflect.Kind
	len  int
}

// enter marks v as on the path, or reports that it already is.
func enter(seen map[visit]bool, v reflect.Value) (visit, bool) {
	k := visit{ptr: v.Pointer(), kind: v.Kind()}
	if v.Kind() == reflect.Slice {
		k.len = v.Len()
	}
	if seen[k] {
		return k, false
	}
	seen[k] = true
	return k, true
}

// jsonNil reports whether json.Marshal renders v as null and so never calls
// MarshalJSON or MarshalText on it: a nil pointer, or a nil interface, or an
// interface whose dynamic value is a nil pointer. The dynamic value is what
// has to be tested — a Value of kind Interface is never of kind Pointer, even
// when it holds one.
func jsonNil(v reflect.Value) bool {
	if v.Kind() == reflect.Interface {
		if v.IsNil() {
			return true
		}
		v = v.Elem()
	}
	return v.Kind() == reflect.Pointer && v.IsNil()
}

func checkStorable(v reflect.Value, path string, seen map[visit]bool) error {
	if !v.IsValid() {
		return nil
	}
	// json.Marshal uses a pointer-receiver MarshalJSON or MarshalText whenever
	// the value is addressable — a slice or array element, or a struct behind a
	// pointer — and prefers it to a value-receiver method, so it is checked
	// first. A json.Marshaler decides its own bytes, but jsonb decides whether
	// it can keep them; a TextMarshaler's bytes go through json's string
	// encoder, so they are checked like any other string.
	if v.CanAddr() && v.Kind() != reflect.Pointer && v.Addr().CanInterface() {
		addr := v.Addr()
		if _, ok := addr.Interface().(json.Marshaler); ok {
			return checkStorableMarshaler(addr, path)
		}
		if _, ok := addr.Interface().(encoding.TextMarshaler); ok {
			_, err := renderStorableTextValue(addr, path)
			return err
		}
	}
	if v.CanInterface() {
		if _, ok := v.Interface().(json.Marshaler); ok {
			return checkStorableMarshaler(v, path)
		}
		if _, ok := v.Interface().(encoding.TextMarshaler); ok {
			// json.Marshal renders a nil pointer as null and never calls
			// MarshalText — including a nil pointer held behind an interface.
			if jsonNil(v) {
				return nil
			}
			_, err := renderStorableTextValue(v, path)
			return err
		}
		// A value that carries a time but declares no marshaller of its own —
		// the ordinary `type CreatedAt time.Time` — is a struct to
		// encoding/json, and its only fields are time.Time's unexported ones.
		// json.Marshal writes it as `{}` and decoding that gives the zero time,
		// so the instant is lost with no error. The time rule below is reached
		// only through a marshaller, which the value does not have, so the
		// value is refused here rather than walked as an ordinary struct.
		if _, ok := carriedTime(v); ok {
			// Name the type json is writing, not the interface it was reached
			// through: a time in an `any` field would otherwise be refused as
			// "a any".
			return &NotStorableError{Path: path, Why: fmt.Sprintf(
				"it is a %s, which carries a time but has no MarshalJSON or MarshalText of its own, so encoding/json writes it as {} and it would be read back as the zero time", reflect.TypeOf(v.Interface()))}
		}
	}
	switch v.Kind() {
	case reflect.String:
		if v.Type() == jsonNumberType {
			// json.Marshal writes a json.Number unquoted, so its text becomes
			// jsonb's numeric rather than a string.
			return checkJSONNumber(v.String(), path)
		}
		if !cairn.StorableText(v.String()) {
			return &NotStorableError{Path: path}
		}
	case reflect.Interface:
		if v.IsNil() {
			return nil
		}
		return checkStorable(v.Elem(), path, seen)
	case reflect.Pointer:
		if v.IsNil() {
			return nil
		}
		k, ok := enter(seen, v)
		if !ok {
			return nil
		}
		defer delete(seen, k)
		return checkStorable(v.Elem(), path, seen)
	case reflect.Struct:
		for _, f := range storableFields(v.Type()) {
			fv, err := v.FieldByIndexErr(f.index)
			if err != nil {
				// An embedded pointer on the path is nil, so json writes no
				// field beyond it.
				continue
			}
			if f.quoted {
				if err := checkStorableQuoted(fv, path+"."+f.path, seen); err != nil {
					return err
				}
				continue
			}
			if err := checkStorable(fv, path+"."+f.path, seen); err != nil {
				return err
			}
		}
	case reflect.Slice:
		if v.IsNil() {
			return nil
		}
		k, ok := enter(seen, v)
		if !ok {
			return nil
		}
		defer delete(seen, k)
		for i := 0; i < v.Len(); i++ {
			if err := checkStorable(v.Index(i), fmt.Sprintf("%s[%d]", path, i), seen); err != nil {
				return err
			}
		}
	case reflect.Array:
		for i := 0; i < v.Len(); i++ {
			if err := checkStorable(v.Index(i), fmt.Sprintf("%s[%d]", path, i), seen); err != nil {
				return err
			}
		}
	case reflect.Map:
		if v.IsNil() {
			return nil
		}
		k, ok := enter(seen, v)
		if !ok {
			return nil
		}
		defer delete(seen, k)
		// Only a key json renders through MarshalText can write two distinct
		// Go keys as one object name: a string-kind key is its own text and an
		// integer key its decimal form, so distinct keys never collide.
		var names map[string]struct{}
		if keyType := v.Type().Key(); keyType.Kind() != reflect.String && keyType.Implements(textMarshalerType) {
			names = make(map[string]struct{}, v.Len())
		}
		iter := v.MapRange()
		for iter.Next() {
			key, err := checkMapKey(iter.Key(), path+" key")
			if err != nil {
				return err
			}
			if names != nil {
				if _, dup := names[key]; dup {
					return &NotStorableError{Path: path, Why: fmt.Sprintf(
						"it has two map keys that both write the JSON name %q, so one entry would be lost", key)}
				}
				names[key] = struct{}{}
			}
			if err := checkStorable(iter.Value(), path+"["+key+"]", seen); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkStorableQuoted checks a struct field whose JSON tag carries the
// `string` option, which makes json.Marshal write the field's scalar inside a
// JSON string. Only a json.Number is checked differently: json writes its
// literal quoted, so jsonb stores text and its numeric range does not matter.
// Everything else takes the ordinary walk — a string still needs storable
// text, and encoding/json ignores the option for a type that decides its own
// bytes. The option is set only for a scalar field or one pointer to it, so
// there is at most one pointer to follow.
func checkStorableQuoted(v reflect.Value, path string, seen map[visit]bool) error {
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil
		}
		v = v.Elem()
	}
	if v.Type() == jsonNumberType {
		if !cairn.StorableText(v.String()) {
			return &NotStorableError{Path: path}
		}
		return nil
	}
	return checkStorable(v, path, seen)
}

// storableField is a field encoding/json writes for a struct type: the index
// path to it, the Go field names along that path for an error message, and
// whether the field's tag carries the `string` option.
type storableField struct {
	index  []int
	path   string
	quoted bool
}

// storableFieldsCache holds the resolved fields of a struct type. The set
// depends only on the type, and Encode walks it for every entry.
var storableFieldsCache sync.Map // reflect.Type -> []storableField

// storableFields returns the fields encoding/json actually writes for a struct
// type, after resolving field-name dominance the way encoding/json does: a
// name reachable through more than one field keeps only its shallowest field,
// a tagged field beats an untagged one at the same depth, and any remaining
// tie drops the name. A field json drops is never stored, so its text is not a
// reason to refuse the value.
func storableFields(t reflect.Type) []storableField {
	if cached, ok := storableFieldsCache.Load(t); ok {
		return cached.([]storableField)
	}
	fields := computeStorableFields(t)
	storableFieldsCache.Store(t, fields)
	return fields
}

// fieldCandidate is one field encoding/json may write, before name dominance
// removes the ones it drops.
type fieldCandidate struct {
	name   string // the JSON key
	index  []int  // path from the root struct
	tagged bool   // its JSON tag named it, which breaks a depth tie
	path   string // its Go field names, for an error message
	quoted bool   // its tag carries the `string` option
}

func computeStorableFields(t reflect.Type) []storableField {
	type queued struct {
		typ   reflect.Type
		index []int
		path  string
	}

	current := []queued{}
	next := []queued{{typ: t}}
	// count is how many times a type was queued at the current depth. A type
	// reachable twice contributes its fields twice, which is what makes the
	// dominance pass drop an ambiguous name rather than pick one.
	var count, nextCount map[reflect.Type]int
	visited := map[reflect.Type]bool{}
	var cands []fieldCandidate

	for len(next) > 0 {
		current, next = next, current[:0]
		count, nextCount = nextCount, map[reflect.Type]int{}
		for _, q := range current {
			if visited[q.typ] {
				continue
			}
			visited[q.typ] = true
			for i := 0; i < q.typ.NumField(); i++ {
				f := q.typ.Field(i)
				if f.Anonymous {
					ft := f.Type
					if ft.Kind() == reflect.Pointer {
						ft = ft.Elem()
					}
					// json.Marshal skips an unexported embedded non-struct, but
					// keeps an unexported embedded struct for its exported fields.
					if f.PkgPath != "" && ft.Kind() != reflect.Struct {
						continue
					}
				} else if f.PkgPath != "" {
					continue
				}
				tag := f.Tag.Get("json")
				if tag == "-" {
					continue
				}
				name, opts, _ := strings.Cut(tag, ",")
				if !validJSONTag(name) {
					// json discards an invalid tag name and falls back to the Go
					// field name, so the field is untagged for dominance too.
					name = ""
				}
				tagged := name != ""

				index := make([]int, len(q.index)+1)
				copy(index, q.index)
				index[len(q.index)] = i
				fieldPath := f.Name
				if q.path != "" {
					fieldPath = q.path + "." + f.Name
				}

				ft := f.Type
				if ft.Name() == "" && ft.Kind() == reflect.Pointer {
					// json follows an unnamed pointer to an embedded struct.
					ft = ft.Elem()
				}
				if name != "" || !f.Anonymous || ft.Kind() != reflect.Struct {
					if name == "" {
						name = f.Name
					}
					c := fieldCandidate{name: name, index: index, tagged: tagged, path: fieldPath, quoted: quotedField(opts, ft)}
					cands = append(cands, c)
					if count[q.typ] > 1 {
						cands = append(cands, c)
					}
					continue
				}

				nextCount[ft]++
				if nextCount[ft] == 1 {
					next = append(next, queued{typ: ft, index: index, path: fieldPath})
				}
			}
		}
	}

	slices.SortFunc(cands, func(a, b fieldCandidate) int {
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
		// The first two are the shallowest. Still equal in depth and tag
		// presence, the name is ambiguous and json writes none of them.
		if len(cands[i].index) == len(cands[i+1].index) && cands[i].tagged == cands[i+1].tagged {
			continue
		}
		out = append(out, cands[i])
	}
	cands = out

	slices.SortFunc(cands, func(a, b fieldCandidate) int { return slices.Compare(a.index, b.index) })
	fields := make([]storableField, len(cands))
	for i, c := range cands {
		fields[i] = storableField{index: c.index, path: c.path, quoted: c.quoted}
	}
	return fields
}

// quotedField reports whether encoding/json writes this field inside a JSON
// string because its tag carries the `string` option. The option applies only
// to a scalar field — string, number or bool — so json ignores it for a
// struct, slice, map or interface, and it follows one unnamed pointer to the
// scalar it points at.
func quotedField(opts string, ft reflect.Type) bool {
	if !slices.Contains(strings.Split(opts, ","), "string") {
		return false
	}
	switch ft.Kind() {
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return true
	}
	return false
}

// validJSONTag reports whether s may name a JSON field, mirroring
// encoding/json's isValidTag: letters, digits and a fixed set of punctuation.
// A name containing a quote, a backslash or a control character is rejected.
func validJSONTag(s string) bool {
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

// checkMapKey checks a map key the way json.Marshal will render it, and returns
// the text that becomes the JSON object key.
//
// json renders a string-kind key from the string itself, and any other key
// type through MarshalText when it implements encoding.TextMarshaler; an
// integer key becomes its decimal form. The first two can carry text the
// ledger cannot keep: json.Marshal escapes a NUL in the key as \u0000 and
// replaces bytes that are not valid UTF-8 with U+FFFD, exactly as it does for
// a string value, so the key text needs the same check. A string-kind key is
// checked as its string, because json ignores a MarshalText on such a type.
// A key that renders a time through time's own RFC 3339 text needs more than
// its text checked: the offset in that text is whole minutes, so a key with
// seconds in its offset decodes as a different instant.
func checkMapKey(k reflect.Value, path string) (string, error) {
	if k.Kind() == reflect.String {
		if !cairn.StorableText(k.String()) {
			return "", &NotStorableError{Path: path}
		}
		return k.String(), nil
	}
	if k.CanInterface() {
		if _, ok := k.Interface().(encoding.TextMarshaler); ok {
			// json.Marshal renders a nil pointer key as the empty string and
			// never calls its MarshalText — including a nil pointer held
			// behind an interface.
			if jsonNil(k) {
				return "", nil
			}
			return renderStorableTextValue(k, path)
		}
	}
	// An integer key becomes its decimal form, which is always storable. The
	// value is only a path for anything else, which json.Marshal will reject.
	return k.String(), nil
}

var (
	timeType          = reflect.TypeFor[time.Time]()
	textMarshalerType = reflect.TypeFor[encoding.TextMarshaler]()
)

// offsetSecondsLayout is RFC 3339 with the zone offset in seconds. time's own
// layouts carry an offset only to the minute, which would print the instant
// that moves and the one it moves to as if they were the same.
const offsetSecondsLayout = "2006-01-02T15:04:05.999999999-07:00:00"

// checkStorableMarshaler calls v's MarshalJSON and checks the bytes jsonb will
// be handed. A nil pointer is storable because json writes null and never
// calls the method, and a marshaller that fails is left to Encode's own
// json.Marshal, which reports that failure once. A value carrying a time is
// the exception: time's own marshaller both fails on a value json cannot write
// — a year outside [0,9999], a timezone hour outside [0,23] — and silently
// moves one whose zone offset it rounds, so a time it writes is held to the
// round trip.
func checkStorableMarshaler(v reflect.Value, path string) error {
	if jsonNil(v) {
		return nil
	}
	t, isTime := carriedTime(v)
	data, err := v.Interface().(json.Marshaler).MarshalJSON()
	if err != nil {
		if !isTime {
			return nil
		}
		return &NotStorableError{Path: path, Why: fmt.Sprintf("it is a time encoding/json cannot write (%v)", err)}
	}
	if err := checkMarshalledJSON(data, path); err != nil {
		return err
	}
	if !isTime {
		return nil
	}
	return checkMarshalledTime(data, t, path)
}

// checkMarshalledTime reports whether a value carrying t is written as the
// instant it holds. Only a JSON string holding RFC 3339 is time's own
// encoding: a type that writes its time another way — a date, null, an object
// around it — has an encoding of its own, and only the bytes are checked.
func checkMarshalledTime(data []byte, t time.Time, path string) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return nil
	}
	var back time.Time
	if err := back.UnmarshalText([]byte(text)); err != nil {
		return nil
	}
	return checkTimeSurvived(t, back, path)
}

// checkTimeSurvived reports a time that time's encoding writes as a different
// instant. Both of time's encodings carry a zone offset only to the minute, so
// an offset with seconds in it decodes as a value that is not Equal to the one
// sent, with no error along the way. A type that writes its time at a coarser
// RFC 3339 precision loses the fraction of a second instead, and the refusal
// says which part moved so the caller is not sent after the wrong cause.
func checkTimeSurvived(t, back time.Time, path string) error {
	if back.Equal(t) {
		return nil
	}
	if t.Truncate(time.Second).Equal(back) {
		return &NotStorableError{Path: path, Why: fmt.Sprintf(
			"it is %s, whose encoding drops the fraction of a second, so it would be stored as %s",
			t.Format(offsetSecondsLayout), back.Format(offsetSecondsLayout))}
	}
	return &NotStorableError{Path: path, Why: fmt.Sprintf(
		"it is %s, whose zone offset time's encoding writes only to the minute, so it would be stored as %s",
		t.Format(offsetSecondsLayout), back.Format(offsetSecondsLayout))}
}

// carriedTime returns the instant a value carries: the value itself when it is
// a time.Time, a pointer to one, a named type whose underlying type is
// time.Time, or a struct with one of those embedded in an exported field,
// which is how a named type delegates its encoding to time. A value or a map
// key both reach it, as does either behind an interface — the walk reaches a
// time held in an `any`, as in Meta.Extra, as the interface value itself. The
// caller still has to tell that delegation from a type with an encoding of its
// own.
func carriedTime(v reflect.Value) (time.Time, bool) {
	for v.Kind() == reflect.Interface && !v.IsNil() {
		v = v.Elem()
	}
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return time.Time{}, false
		}
		return carriedTime(v.Elem())
	}
	return valueTime(v)
}

// valueTime returns the instant an addressable, non-pointer value carries, for
// the shapes carriedTime lists.
func valueTime(v reflect.Value) (time.Time, bool) {
	t := v.Type()
	if t == timeType {
		return v.Interface().(time.Time), true
	}
	if t.ConvertibleTo(timeType) {
		return v.Convert(timeType).Interface().(time.Time), true
	}
	if t.Kind() != reflect.Struct {
		return time.Time{}, false
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.Anonymous || f.PkgPath != "" {
			// An unexported embedded field cannot be read through reflect, so
			// a time behind one is left to Encode's json.Marshal.
			continue
		}
		fv, ft := v.Field(i), f.Type
		if ft.Kind() == reflect.Pointer {
			if fv.IsNil() {
				continue
			}
			fv, ft = fv.Elem(), ft.Elem()
		}
		switch {
		case ft == timeType:
			return fv.Interface().(time.Time), true
		case ft.ConvertibleTo(timeType):
			return fv.Convert(timeType).Interface().(time.Time), true
		}
	}
	return time.Time{}, false
}

// renderStorableTextValue returns the text json writes for a value or map key
// that implements encoding.TextMarshaler, and refuses text the ledger cannot
// store. A value that carries a time is held to the instant its text survives:
// json writes an object key through MarshalText and reads it back with
// UnmarshalText, and it writes a value through the same encoder, so both have
// the same round trip.
func renderStorableTextValue(v reflect.Value, path string) (string, error) {
	if t, ok := carriedTime(v); ok {
		return renderStorableTimeText(v, t, path)
	}
	return renderStorableText(v, path)
}

// renderStorableTimeText checks a value or map key whose text is time's own
// RFC 3339 text, and returns that text for the value's path. A text that does
// not parse as a time is a time-like type with an encoding of its own; only its
// text is checked.
func renderStorableTimeText(v reflect.Value, t time.Time, path string) (string, error) {
	text, err := v.Interface().(encoding.TextMarshaler).MarshalText()
	if err != nil {
		return "", &NotStorableError{Path: path, Why: fmt.Sprintf("it is a time encoding/json cannot write (%v)", err)}
	}
	if !cairn.StorableText(string(text)) {
		return "", &NotStorableError{Path: path}
	}
	var back time.Time
	if err := back.UnmarshalText(text); err != nil {
		return string(text), nil
	}
	if err := checkTimeSurvived(t, back, path); err != nil {
		return "", err
	}
	return string(text), nil
}

// checkMarshalledJSON reports whether the JSON a MarshalJSON returned can be
// stored in jsonb and read back unchanged. json.Marshal compacts those bytes
// but does not sanitize them, so they reach the entry as they are: a string in
// them that is not valid UTF-8 is rejected by jsonb as an invalid byte
// sequence (SQLSTATE 22021), and a NUL or an unpaired UTF-16 surrogate escape
// is rejected as an unsupported Unicode escape (SQLSTATE 22P05). The bytes are
// the type's to decide, but what jsonb can keep is not.
//
// A number in those bytes is checked too: jsonb parses it into numeric, whose
// range is narrower than JSON's, and a member name that appears twice in one
// object is refused, because json.Unmarshal and jsonb both keep one member
// where the bytes held two values.
//
// The replacement-character escape is refused for a different reason, and it
// is the one refusal here that can be a false positive. A marshaler built on
// an inner json.Marshal — `type plain T; return json.Marshal(plain(v))` — has
// that encoder replace each invalid byte with \ufffd, so the bytes that come
// back are valid JSON and jsonb accepts them: the entry holds a replacement
// character where the caller's byte was, text the caller never sent.
// encoding/json never escapes a genuine U+FFFD rune — it writes it raw, as its
// three UTF-8 bytes — and escapes no other rune as \ufffd, so in bytes it
// produced the escape means it replaced something. A marshaler may return
// bytes another encoder wrote, though: a json.RawMessage from Python's default
// json.dumps escapes every non-ASCII rune, so a genuine U+FFFD arrives as
// \ufffd, and jsonb would store it faithfully. The codec cannot tell the two
// apart, so it refuses both rather than let a replaced byte through.
func checkMarshalledJSON(data []byte, path string) error {
	if !utf8.Valid(data) {
		return &NotStorableError{Path: path}
	}
	for i := 0; i < len(data); {
		if data[i] != '\\' || i+1 >= len(data) {
			i++
			continue
		}
		if data[i+1] != 'u' {
			// An escaped quote, backslash or control character.
			i += 2
			continue
		}
		u, ok := jsonHex4(data[i+2:])
		if !ok {
			// Not JSON at all: json.Marshal refuses it, so there is no entry
			// to keep.
			return nil
		}
		switch {
		case u == 0, u == utf8.RuneError, u >= 0xdc00 && u <= 0xdfff:
			// A NUL; a replacement-character escape; or a low surrogate with
			// no high surrogate before it. In bytes encoding/json produced
			// the escape stands in for a byte it could not decode, but another
			// encoder may have written a genuine U+FFFD that way, and the two
			// are indistinguishable here; both are refused.
			return &NotStorableError{Path: path}
		case u >= 0xd800 && u <= 0xdbff:
			// A high surrogate is storable only as half of a pair.
			lo, paired := rune(0), false
			if i+12 <= len(data) && data[i+6] == '\\' && data[i+7] == 'u' {
				lo, paired = jsonHex4(data[i+8:])
			}
			if !paired || lo < 0xdc00 || lo > 0xdfff {
				return &NotStorableError{Path: path}
			}
			i += 12
			continue
		}
		i += 6
	}
	if err := checkMarshalledNames(data, path); err != nil {
		return err
	}
	return checkMarshalledNumbers(data, path)
}

// checkMarshalledNames refuses bytes in which one JSON object names a member
// twice. json.Unmarshal and Postgres jsonb both keep one member where the
// bytes held two, so a repeated name silently drops a value the marshaler
// wrote. Reading the bytes as tokens finds a repeated name at any depth,
// including one written with an escape, because a token carries the string it
// names rather than the bytes that spell it. Bytes that are not JSON are left
// to json.Marshal, which refuses them, so there is no entry to keep.
func checkMarshalledNames(data []byte, path string) error {
	if bytes.IndexByte(data, '{') < 0 {
		// No object, so no member name to repeat. A time is written as a
		// string, and decoding every one of them to learn that is waste.
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	// A number outside float64's range is still a number jsonb can keep, and
	// the decoder would abandon the scan at it and never reach a repeated name
	// after it.
	dec.UseNumber()
	return checkJSONNames(dec, path)
}

// checkJSONNames reads one JSON value from dec, refusing an object in it that
// names a member twice. Bytes the decoder cannot read are left to json.Marshal,
// which refuses them, so a read error ends the check rather than the entry.
func checkJSONNames(dec *json.Decoder, path string) error {
	tok, err := dec.Token()
	if err != nil {
		return nil
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil // a scalar value or member name
	}
	switch delim {
	case '{':
		names := map[string]struct{}{}
		for dec.More() {
			tok, err := dec.Token()
			if err != nil {
				return nil
			}
			name, ok := tok.(string)
			if !ok {
				return nil
			}
			if _, dup := names[name]; dup {
				return &NotStorableError{Path: path, Why: fmt.Sprintf(
					"its JSON names the member %q twice, so one of the two values would be lost", name)}
			}
			names[name] = struct{}{}
			if err := checkJSONNames(dec, path); err != nil {
				return err
			}
		}
		_, _ = dec.Token() // '}'
	case '[':
		for dec.More() {
			if err := checkJSONNames(dec, path); err != nil {
				return err
			}
		}
		_, _ = dec.Token() // ']'
	}
	return nil
}

// jsonNumberType is encoding/json's number literal passthrough. Its Go kind is
// String, but json.Marshal writes it as a bare number rather than a quoted
// string, so its text has to be held to the range jsonb's numeric holds.
var jsonNumberType = reflect.TypeFor[json.Number]()

const (
	// jsonb stores a JSON number as Postgres numeric, which holds at most
	// 131072 digits before the decimal point and 16383 after it.
	maxNumericIntegerDigits = 131072
	maxNumericScale         = 16383
	// numeric_in refuses an exponent at or past this value, whatever the
	// mantissa is. It is a limit on the exponent itself, applied before the
	// mantissa is counted, so a zero mantissa is no exemption: 0e1073741823
	// is storable and 0e1073741824 is not. A negative exponent this large is
	// already refused by the scale limit, which it exceeds by far.
	maxNumericExponent = 1 << 30
)

// checkMarshalledNumbers refuses a JSON number in data that jsonb cannot
// store. json.Marshal compacts a MarshalJSON's bytes but does not parse their
// numbers, so a number out of numeric's range reaches the insert and fails
// there with a raw SQLSTATE. A number token is the only place a bare digit
// appears outside a string, so the strings are skipped and every other digit
// run is a number to check.
func checkMarshalledNumbers(data []byte, path string) error {
	for i := 0; i < len(data); {
		switch c := data[i]; {
		case c == '"':
			i++
			for i < len(data) && data[i] != '"' {
				if data[i] == '\\' {
					i++
				}
				i++
			}
			i++
		case c == '-' || isJSONNumberDigit(c):
			end := i + 1
			for end < len(data) && isJSONNumberByte(data[end]) {
				end++
			}
			if err := checkJSONNumber(string(data[i:end]), path); err != nil {
				return err
			}
			i = end
		default:
			i++
		}
	}
	return nil
}

// checkJSONNumber reports whether the JSON number literal lit fits in jsonb,
// naming path when it does not. An empty literal is json.Number's zero value,
// which json.Marshal writes as 0. A literal that is not a JSON number is
// accepted: json.Marshal refuses it, so there is no entry to keep.
//
// jsonb parses the literal into Postgres numeric, whose limits are
// independent. The scale is the fraction's length less the exponent, floored
// at zero, and trailing zeros count because numeric keeps the scale it was
// given; a negative exponent moves zeros into the fraction, which is why
// 1e-16384 is refused. The digits before the decimal point are the literal's
// significant digits, shifted by the exponent, so a zero mantissa has none
// however large its exponent: 0e200000 is storable. The exponent itself is
// bounded too, and that limit numeric_in applies before the mantissa matters,
// so 0e1073741824 is not storable however few significant digits it has.
func checkJSONNumber(lit, path string) error {
	i := 0
	if i < len(lit) && lit[i] == '-' {
		i++
	}
	intStart := i
	for i < len(lit) && isJSONNumberDigit(lit[i]) {
		i++
	}
	intPart := lit[intStart:i]
	if intPart == "" || (len(intPart) > 1 && intPart[0] == '0') {
		// Not a JSON number: it has no integer digits, or a leading zero.
		return nil
	}
	fracStart, fracEnd := i, i
	if i < len(lit) && lit[i] == '.' {
		i++
		fracStart = i
		for i < len(lit) && isJSONNumberDigit(lit[i]) {
			i++
		}
		fracEnd = i
		if fracEnd == fracStart {
			return nil
		}
	}
	// hugeExponent is far past anything that could still be storable, and
	// saturating there keeps the arithmetic below well inside int64.
	const hugeExponent = int64(1) << 40
	exp := int64(0)
	if i < len(lit) && (lit[i] == 'e' || lit[i] == 'E') {
		i++
		neg := false
		if i < len(lit) && (lit[i] == '+' || lit[i] == '-') {
			neg = lit[i] == '-'
			i++
		}
		expStart := i
		for i < len(lit) && isJSONNumberDigit(lit[i]) {
			i++
		}
		if i == expStart {
			return nil
		}
		digits := strings.TrimLeft(lit[expStart:i], "0")
		if len(digits) > 12 {
			exp = hugeExponent
		} else {
			for _, c := range []byte(digits) {
				exp = exp*10 + int64(c-'0')
			}
		}
		if neg {
			exp = -exp
		}
	}
	if i != len(lit) {
		// Trailing text: not a JSON number, so json.Marshal refuses it.
		return nil
	}
	if exp >= maxNumericExponent {
		return notStorableExponent(lit, path)
	}
	fracLen := int64(fracEnd - fracStart)
	if fracLen-exp > maxNumericScale {
		return notStorableNumber(lit, path)
	}
	if zero, significant := numberDigits(intPart, lit[fracStart:fracEnd]); !zero &&
		significant-fracLen+exp > maxNumericIntegerDigits {
		return notStorableNumber(lit, path)
	}
	return nil
}

// numberDigits returns whether every digit of a JSON number's mantissa is a
// zero, and how many significant digits it has: its integer digits when the
// integer part is not zero, otherwise the fraction from its first nonzero
// digit. Trailing zeros count, as numeric's scale keeps them.
func numberDigits(intPart, frac string) (zero bool, significant int64) {
	if intPart != "0" {
		return false, int64(len(intPart) + len(frac))
	}
	first := strings.IndexFunc(frac, func(r rune) bool { return r != '0' })
	if first < 0 {
		return true, 0
	}
	return false, int64(len(frac) - first)
}

// notStorableNumber refuses a number literal jsonb cannot hold, showing enough
// of it to identify the value without repeating a payload that may be huge.
func notStorableNumber(lit, path string) error {
	return &NotStorableError{Path: path, Why: fmt.Sprintf(
		"it is the JSON number %s, which jsonb cannot store: numeric holds at most %d digits before the decimal point and %d after it",
		numberExcerpt(lit), maxNumericIntegerDigits, maxNumericScale)}
}

// notStorableExponent refuses a literal whose exponent numeric_in rejects
// before it looks at the mantissa, so the digit limits are not what stops it.
func notStorableExponent(lit, path string) error {
	return &NotStorableError{Path: path, Why: fmt.Sprintf(
		"it is the JSON number %s, which jsonb cannot store: numeric refuses an exponent at or past %d",
		numberExcerpt(lit), maxNumericExponent)}
}

// numberExcerpt is enough of a number literal to identify the value without
// repeating a payload that may be huge.
func numberExcerpt(lit string) string {
	const shown = 40
	if len(lit) > shown {
		return lit[:shown] + "..."
	}
	return lit
}

// isJSONNumberDigit reports whether c is a decimal digit of a JSON number.
func isJSONNumberDigit(c byte) bool { return c >= '0' && c <= '9' }

// isJSONNumberByte reports whether c may appear in a JSON number token. A run
// of them from a '-' or a digit is the token; checkJSONNumber decides whether
// it is a number at all.
func isJSONNumberByte(c byte) bool {
	return isJSONNumberDigit(c) || c == '-' || c == '+' || c == '.' || c == 'e' || c == 'E'
}

// jsonHex4 reads the four hex digits of a \u escape, reporting whether b holds
// them.
func jsonHex4(b []byte) (rune, bool) {
	if len(b) < 4 {
		return 0, false
	}
	var u rune
	for _, c := range b[:4] {
		switch {
		case c >= '0' && c <= '9':
			c -= '0'
		case c >= 'a' && c <= 'f':
			c = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			c = c - 'A' + 10
		default:
			return 0, false
		}
		u = u<<4 | rune(c)
	}
	return u, true
}

// renderStorableText calls v's MarshalText and returns the text json.Marshal
// will write for it, refusing text the ledger cannot store.
//
// json writes a TextMarshaler's bytes through its own string encoder, so bytes
// that are not valid UTF-8 become U+FFFD — text the caller never sent — and a
// NUL is escaped as \u0000, which jsonb rejects. The bytes MarshalText returns
// are therefore not the bytes the ledger will hold. A value and a map key both
// reach that encoder, so both are checked here.
func renderStorableText(v reflect.Value, path string) (string, error) {
	text, err := v.Interface().(encoding.TextMarshaler).MarshalText()
	if err != nil {
		return "", err
	}
	if !cairn.StorableText(string(text)) {
		return "", &NotStorableError{Path: path}
	}
	return string(text), nil
}

// EncodeAll encodes a slice, preserving order.
func (c *Codec[T]) EncodeAll(vs []T) ([]Envelope, error) {
	out := make([]Envelope, 0, len(vs))
	for _, v := range vs {
		env, err := c.Encode(v)
		if err != nil {
			return nil, err
		}
		out = append(out, env)
	}
	return out, nil
}

// Latest runs an envelope's data through its type's upcasters and returns the
// current version's JSON, without decoding it.
func (c *Codec[T]) Latest(env Envelope) (json.RawMessage, error) {
	_, data, err := c.upcast(env)
	return data, err
}

func (c *Codec[T]) upcast(env Envelope) (*entry, json.RawMessage, error) {
	e, ok := c.byName[env.Type]
	if !ok {
		return nil, nil, fmt.Errorf("codec: unknown type %q", env.Type)
	}
	if env.Version > e.version {
		return nil, nil, fmt.Errorf("codec: %s version %d is newer than this build's %d", env.Type, env.Version, e.version)
	}
	data := env.Data
	for v := env.Version; v < e.version; v++ {
		up, ok := e.upcasters[v]
		if !ok {
			return nil, nil, fmt.Errorf("codec: no upcaster for %s from version %d", env.Type, v)
		}
		var err error
		if data, err = up(data); err != nil {
			return nil, nil, fmt.Errorf("codec: upcasting %s from version %d: %w", env.Type, v, err)
		}
	}
	return e, data, nil
}

// Decode upcasts an envelope to its type's current version and unmarshals it.
func (c *Codec[T]) Decode(env Envelope) (T, error) {
	var zero T
	e, data, err := c.upcast(env)
	if err != nil {
		return zero, err
	}
	ptr := reflect.New(e.typ)
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(ptr.Interface()); err != nil {
		return zero, fmt.Errorf("codec: decoding %s: %w", env.Type, err)
	}
	return ptr.Elem().Interface().(T), nil
}

// DecodeAll decodes a slice, preserving order.
func (c *Codec[T]) DecodeAll(envs []Envelope) ([]T, error) {
	out := make([]T, 0, len(envs))
	for _, env := range envs {
		v, err := c.Decode(env)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// Registration identifies one type a Codec holds: the sum type's Go identity,
// the name it is stored under, its current version, and the versions that have
// an upcaster to the next one.
type Registration struct {
	Sum     string
	Name    string
	Version int
	Upcasts []int
}

// Registrations returns every type registered with c, sorted by sum type and
// name. It is the runtime half of the check against a generated manifest: a
// test compares what a program's codecs actually registered with what the
// static extractor wrote, so an upcaster that never runs, or a registration the
// extractor missed, fails there instead of when an old entry is decoded.
func (c *Codec[T]) Registrations() []Registration {
	sum := goTypeString(reflect.TypeFor[T]())
	out := make([]Registration, 0, len(c.byName))
	for _, e := range c.byName {
		ups := make([]int, 0, len(e.upcasters))
		for v := range e.upcasters {
			ups = append(ups, v)
		}
		slices.Sort(ups)
		out = append(out, Registration{Sum: sum, Name: e.name, Version: e.version, Upcasts: ups})
	}
	sortRegistrations(out)
	return out
}

// CheckRegistrations reports every difference between the codecs a manifest
// lists and the codecs a program built. want is the manifest's list, got the
// built codecs'. It returns one message per difference, sorted; an empty
// result means they agree.
func CheckRegistrations(want, got []Registration) []string {
	w, g := registrationMap(want), registrationMap(got)
	var problems []string
	for k, r := range w {
		o, ok := g[k]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("%s (%s) is in the manifest but not registered by the codecs", r.Name, r.Sum))
			continue
		case r.Version != o.Version:
			problems = append(problems, fmt.Sprintf("%s (%s) is version %d in the manifest but version %d in the codecs", r.Name, r.Sum, r.Version, o.Version))
			continue
		}
		for _, v := range r.Upcasts {
			if !slices.Contains(o.Upcasts, v) {
				problems = append(problems, fmt.Sprintf("%s (%s) has an upcaster from version %d in the manifest but not in the codecs", r.Name, r.Sum, v))
			}
		}
		for _, v := range o.Upcasts {
			if !slices.Contains(r.Upcasts, v) {
				problems = append(problems, fmt.Sprintf("%s (%s) has an upcaster from version %d in the codecs but not in the manifest", r.Name, r.Sum, v))
			}
		}
	}
	for k, r := range g {
		if _, ok := w[k]; !ok {
			problems = append(problems, fmt.Sprintf("%s (%s) is registered by the codecs but not in the manifest", r.Name, r.Sum))
		}
	}
	slices.Sort(problems)
	return problems
}

func registrationMap(rs []Registration) map[string]Registration {
	m := make(map[string]Registration, len(rs))
	for _, r := range rs {
		m[r.Sum+"\x00"+r.Name] = r
	}
	return m
}

func sortRegistrations(rs []Registration) {
	slices.SortFunc(rs, func(a, b Registration) int {
		return cmp.Or(cmp.Compare(a.Sum, b.Sum), cmp.Compare(a.Name, b.Name))
	})
}

// goTypeString renders a runtime type as go/types does for the manifest: a
// named type with its full import path, a basic type by name, an unnamed type
// in go/types' own spelling, and an instantiated generic's type arguments
// separated as go/types separates them. reflect's Type.String is not that
// spelling — it writes `interface {}` and `struct { X int }` where go/types
// writes `any` and `struct{X int}`, and joins a generic's type arguments with
// "," where go/types writes ", " — so an unnamed composite is built here and a
// name is normalized rather than borrowed from it. `cmd/cairn-manifest` renders
// the other half with types.TypeString, and a sum type the two name differently
// fails codec.CheckRegistrations in both directions for one correct codec.
func goTypeString(t reflect.Type) string {
	// A defined type is named however its kind looks: `type Listing []string`
	// is example.com/x.Listing to go/types, not []string. Ask for the name
	// before expanding a composite, or the runtime half of the manifest
	// cross-check names a different type than the static half.
	if t.Name() != "" {
		if t.PkgPath() == "" {
			return goTypeArgsString(t.Name())
		}
		return goTypeArgsString(t.PkgPath() + "." + t.Name())
	}
	switch t.Kind() {
	case reflect.Pointer:
		return "*" + goTypeString(t.Elem())
	case reflect.Slice:
		return "[]" + goTypeString(t.Elem())
	case reflect.Array:
		return "[" + strconv.Itoa(t.Len()) + "]" + goTypeString(t.Elem())
	case reflect.Map:
		return "map[" + goTypeString(t.Key()) + "]" + goTypeString(t.Elem())
	case reflect.Chan:
		switch t.ChanDir() {
		case reflect.RecvDir:
			return "<-chan " + goTypeString(t.Elem())
		case reflect.SendDir:
			return "chan<- " + goTypeString(t.Elem())
		}
		return "chan " + goTypeString(t.Elem())
	case reflect.Func:
		return goFuncString(t)
	case reflect.Struct:
		return goStructString(t)
	case reflect.Interface:
		return goInterfaceString(t)
	}
	return t.String()
}

// goTypeArgsString rewrites the type-argument list of an instantiated generic
// name in go/types' spelling. reflect renders `Pair[Key,string]` where go/types
// writes `Pair[Key, string]`, so without this a generic sum is named differently
// by the two halves of the manifest cross-check. reflect exposes the type
// arguments only as the text of Name(), so each is rewritten in place; recursing
// into an argument reaches a multi-argument instantiation nested inside another.
func goTypeArgsString(name string) string {
	open := strings.IndexByte(name, '[')
	if open < 0 {
		return name
	}
	args, end, ok := splitTypeArgs(name, open)
	if !ok {
		return name
	}
	for i, arg := range args {
		args[i] = goTypeArgsString(strings.TrimSpace(arg))
	}
	return name[:open+1] + strings.Join(args, ", ") + name[end:]
}

// splitTypeArgs splits the type-argument list that starts at name[open] and
// returns its arguments with the index of the closing bracket. Brackets,
// parens and braces are counted so a comma inside a nested list is not a
// separator.
func splitTypeArgs(name string, open int) ([]string, int, bool) {
	depth := 0
	start := open + 1
	var args []string
	for i := open; i < len(name); i++ {
		switch c := name[i]; c {
		case '[', '(', '{':
			depth++
		case ']', ')', '}':
			depth--
			if depth == 0 {
				return append(args, name[start:i]), i, true
			}
		case ',':
			if depth == 1 {
				args = append(args, name[start:i])
				start = i + 1
			}
		}
	}
	return nil, 0, false
}

// goInterfaceString writes an interface as `any` or `interface{M() int}`.
// go/types spells the empty interface `any`, and the extractor unaliases a sum
// written that way to it, so the empty interface is `any` here. reflect has one
// type for `any` and a written `interface{}` and cannot tell them apart, so a
// sum spelled `interface{}` still names differently in the two halves.
func goInterfaceString(t reflect.Type) string {
	if t.NumMethod() == 0 {
		return "any"
	}
	methods := make([]string, 0, t.NumMethod())
	for i := range t.NumMethod() {
		m := t.Method(i)
		methods = append(methods, m.Name+strings.TrimPrefix(goFuncString(m.Type), "func"))
	}
	return "interface{" + strings.Join(methods, "; ") + "}"
}

// goStructString writes a struct as `struct{X int; Y string}`, the field name
// omitted for an embedded field and the tag quoted as go/types quotes it.
func goStructString(t reflect.Type) string {
	fields := make([]string, 0, t.NumField())
	for i := range t.NumField() {
		f := t.Field(i)
		field := goTypeString(f.Type)
		if !f.Anonymous {
			field = f.Name + " " + field
		}
		if f.Tag != "" {
			field += " " + strconv.Quote(string(f.Tag))
		}
		fields = append(fields, field)
	}
	return "struct{" + strings.Join(fields, "; ") + "}"
}

// goFuncString writes a signature as `func(int, ...string) (int, error)`.
func goFuncString(t reflect.Type) string {
	params := make([]string, 0, t.NumIn())
	for i := range t.NumIn() {
		in := t.In(i)
		if t.IsVariadic() && i == t.NumIn()-1 {
			in = in.Elem()
			params = append(params, "..."+goTypeString(in))
			continue
		}
		params = append(params, goTypeString(in))
	}
	s := "func(" + strings.Join(params, ", ") + ")"
	switch t.NumOut() {
	case 0:
		return s
	case 1:
		return s + " " + goTypeString(t.Out(0))
	}
	results := make([]string, 0, t.NumOut())
	for i := range t.NumOut() {
		results = append(results, goTypeString(t.Out(i)))
	}
	return s + " (" + strings.Join(results, ", ") + ")"
}

// Registrations returns the registrations of all four codecs, sorted. A nil
// codec has no registrations to report; spectest allows a partial Set, so it is
// skipped rather than dereferenced.
func (s *Set[M, R, Ev, Ef]) Registrations() []Registration {
	var out []Registration
	if s.Messages != nil {
		out = append(out, s.Messages.Registrations()...)
	}
	if s.Results != nil {
		out = append(out, s.Results.Registrations()...)
	}
	if s.Events != nil {
		out = append(out, s.Events.Registrations()...)
	}
	if s.Effects != nil {
		out = append(out, s.Effects.Registrations()...)
	}
	sortRegistrations(out)
	return out
}

// Set is the four codecs a Decider's values are stored through: its messages,
// results, events and effects. The ledger stores every entry through one, and
// the checker round-trips every value through one (D6).
type Set[M, R, Ev, Ef any] struct {
	Messages *Codec[M]
	// Results encodes what an accepted message returns. A single struct R
	// registers as Register[R, R].
	Results *Codec[R]
	Events  *Codec[Ev]
	Effects *Codec[Ef]
}
