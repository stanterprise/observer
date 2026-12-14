package partition_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/stanterprise/observer/internal/partition"
	"google.golang.org/protobuf/encoding/protojson"
)

// The reference implementation parses the whole payload with encoding/json's
// token decoder into an ordered tree and then applies the documented rules to
// it: the first occurrence of each member wins, null and absent members are
// empty, and members of the wrong type are errors. KeyFromJSON has to agree
// with it on every valid JSON document.

type refNode struct {
	kind    byte // 'o' object, 'a' array, 's' string, 'n' null, 'x' number or boolean
	str     string
	members []refMember
}

type refMember struct {
	key string
	val *refNode
}

func parseReference(data []byte) (*refNode, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber() // numbers are only skipped; do not convert them (1E700 overflows float64)
	n, err := parseRefValue(dec)
	if err != nil {
		return nil, err
	}
	if tok, err := dec.Token(); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("trailing data: %v", tok)
		}
		return nil, err
	}
	return n, nil
}

func parseRefValue(dec *json.Decoder) (*refNode, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch v := tok.(type) {
	case json.Delim:
		n := &refNode{kind: 'a'}
		if v == '{' {
			n.kind = 'o'
		}
		for dec.More() {
			var key string
			if n.kind == 'o' {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				ks, ok := kt.(string)
				if !ok {
					return nil, fmt.Errorf("object key is %T, not a string", kt)
				}
				key = ks
			}
			val, err := parseRefValue(dec)
			if err != nil {
				return nil, err
			}
			if n.kind == 'o' {
				n.members = append(n.members, refMember{key, val})
			}
		}
		if _, err := dec.Token(); err != nil { // closing delimiter
			return nil, err
		}
		return n, nil
	case string:
		return &refNode{kind: 's', str: v}, nil
	case nil:
		return &refNode{kind: 'n'}, nil
	}
	return &refNode{kind: 'x'}, nil
}

func (n *refNode) first(names []string) *refNode {
	for _, m := range n.members {
		if slices.Contains(names, m.key) {
			return m.val
		}
	}
	return nil
}

type refSpec struct {
	container []string // accepted spellings; nil: the fields are at the top level
	runID     []string
	id        []string // nil: the key has no id
	strip     bool     // the id is a "{runId}-{testId}" reference
}

func refSpecFor(eventType string) refSpec {
	runID := []string{"run_id", "runId"}
	switch eventType {
	case partition.TypeTestBegin, partition.TypeTestEnd:
		return refSpec{container: []string{"test_case", "testCase"}, runID: runID, id: []string{"id"}}
	case partition.TypeTestFailure, partition.TypeTestError:
		return refSpec{runID: runID, id: []string{"test_id", "testId"}}
	case partition.TypeStepBegin, partition.TypeStepEnd:
		return refSpec{container: []string{"step"}, runID: runID, id: []string{"test_case_id", "testCaseId"}, strip: true}
	case partition.TypeSuiteBegin, partition.TypeSuiteEnd:
		return refSpec{container: []string{"suite"}, runID: runID, id: []string{"id"}}
	case partition.TypeRunStart:
		return refSpec{runID: runID}
	}
	panic("not a keyed event type: " + eventType)
}

func refString(n *refNode) (string, error) {
	switch {
	case n == nil, n.kind == 'n':
		return "", nil
	case n.kind == 's':
		return n.str, nil
	}
	return "", errors.New("member is not a string")
}

func referenceKey(eventType string, root *refNode) (partition.Key, error) {
	spec := refSpecFor(eventType)
	if root.kind != 'o' {
		return partition.Key{}, errors.New("payload is not an object")
	}
	obj := root
	if spec.container != nil {
		c := root.first(spec.container)
		switch {
		case c == nil, c.kind == 'n':
			return partition.Key{}, nil
		case c.kind != 'o':
			return partition.Key{}, errors.New("container is not an object")
		}
		obj = c
	}
	runID, err := refString(obj.first(spec.runID))
	if err != nil {
		return partition.Key{}, err
	}
	var id string
	if spec.id != nil {
		if id, err = refString(obj.first(spec.id)); err != nil {
			return partition.Key{}, err
		}
	}
	if spec.strip {
		id = partition.ExtractTestID(id, runID)
	}
	return partition.Key{RunID: runID, ID: id}, nil
}

type agreement struct{ keys, nonEmpty, errs int }

// checkAgainstReference compares KeyFromJSON with the reference for every
// keyed event type. data must be valid JSON.
func checkAgainstReference(t testing.TB, data []byte, stats map[string]*agreement) {
	t.Helper()
	root, err := parseReference(data)
	if err != nil {
		t.Fatalf("reference cannot parse valid JSON %q: %v", data, err)
	}
	for _, typ := range keyedTypes() {
		want, wantErr := referenceKey(typ, root)
		got, err := partition.KeyFromJSON(typ, data)
		a := &agreement{}
		if stats != nil {
			if stats[typ] == nil {
				stats[typ] = a
			}
			a = stats[typ]
		}
		switch {
		case wantErr != nil:
			a.errs++
			if !errors.Is(err, partition.ErrInvalidMessage) {
				t.Fatalf("%s: KeyFromJSON(%q) = %+v, %v; reference reports %q, want ErrInvalidMessage", typ, data, got, err, wantErr)
			}
		case err != nil:
			t.Fatalf("%s: KeyFromJSON(%q) failed: %v; reference found %+v", typ, data, err, want)
		case got != want:
			t.Fatalf("%s: KeyFromJSON(%q) = %+v, reference found %+v", typ, data, got, want)
		default:
			a.keys++
			if want.RunID != "" && want.ID != "" {
				a.nonEmpty++
			}
		}
	}
}

func TestReferenceAgreesWithHandcrafted(t *testing.T) {
	for _, tt := range handcrafted {
		t.Run(tt.name, func(t *testing.T) {
			if !json.Valid([]byte(tt.json)) {
				t.Skip("not valid JSON; the reference does not apply")
			}
			root, err := parseReference([]byte(tt.json))
			if err != nil {
				t.Fatal(err)
			}
			got, err := referenceKey(tt.typ, root)
			if err != nil || got != tt.want {
				t.Errorf("reference = %+v, %v; handcrafted expectation %+v", got, err, tt.want)
			}
			checkAgainstReference(t, []byte(tt.json), nil)
		})
	}
}

// docGen writes random but valid JSON documents full of the member names the
// extraction cares about, in every spelling, order, nesting and encoding.
type docGen struct{ rng *rand.Rand }

var genAlphabet = []string{
	"a", "b", "Z", "0", "9", "-", "_", "/", `"`, `\`, "<", ">", "&", "\n", "\t", "\x00", "\u2028",
	"é", "日", "😀", " ", "{", "}", "[", "]", ",", ":", "run1", "id", `\u0041`, "%",
}

// Weighted towards the names that matter.
var genNames = []string{
	"id", "id", "id", "run_id", "run_id", "runId", "test_id", "testId", "test_case_id", "testCaseId",
	"test_case", "test_case", "testCase", "step", "suite", "metadata", "name", "x", "", "ID", "Run_Id", "run_id ", "RUN_ID",
}

var genContainers = []string{"test_case", "testCase", "step", "suite"}
var genFields = []string{"id", "run_id", "runId", "test_id", "testId", "test_case_id", "testCaseId"}

func (g *docGen) text(maxPieces int) string {
	var sb strings.Builder
	for i, n := 0, g.rng.IntN(maxPieces+1); i < n; i++ {
		sb.WriteString(genAlphabet[g.rng.IntN(len(genAlphabet))])
	}
	return sb.String()
}

func escapeAll(s string) string {
	var sb strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			sb.WriteRune(r)
		case r >= 0x10000:
			r1, r2 := utf16.EncodeRune(r)
			fmt.Fprintf(&sb, `\u%04x\u%04x`, r1, r2)
		default:
			fmt.Fprintf(&sb, `\u%04x`, r)
		}
	}
	return sb.String()
}

func escapeMinimal(s string) string {
	var sb strings.Builder
	for _, r := range s {
		switch {
		case r == '"':
			sb.WriteString(`\"`)
		case r == '\\':
			sb.WriteString(`\\`)
		case r < 0x20:
			fmt.Fprintf(&sb, `\u%04x`, r)
		default:
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// literal encodes s as a JSON string in one of three styles: encoding/json's
// (which escapes <, >, & and U+2028), everything as \u escapes, or raw text
// with only the mandatory escapes.
func (g *docGen) literal(s string) string {
	switch g.rng.IntN(3) {
	case 0:
		b, err := json.Marshal(s)
		if err != nil {
			panic(err)
		}
		return string(b)
	case 1:
		return `"` + escapeAll(s) + `"`
	}
	return `"` + escapeMinimal(s) + `"`
}

func (g *docGen) ws() string {
	if g.rng.IntN(3) != 0 {
		return ""
	}
	const chars = " \t\r\n"
	var sb strings.Builder
	for i, n := 0, 1+g.rng.IntN(3); i < n; i++ {
		sb.WriteByte(chars[g.rng.IntN(len(chars))])
	}
	return sb.String()
}

func (g *docGen) value(depth int) string {
	switch r := g.rng.IntN(100); {
	case r < 35:
		return g.literal(g.text(6))
	case r < 45:
		return "null"
	case r < 55:
		numbers := []string{"0", "-1", "3.14", "1e10", "-2.5E-3", "123456789012345678901234567890"}
		return numbers[g.rng.IntN(len(numbers))]
	case r < 60:
		return []string{"true", "false"}[g.rng.IntN(2)]
	case r < 80 && depth < 3:
		return g.object(depth + 1)
	case depth < 3:
		return g.array(depth + 1)
	}
	return g.literal(g.text(3))
}

func (g *docGen) array(depth int) string {
	var sb strings.Builder
	sb.WriteString("[" + g.ws())
	for i, n := 0, g.rng.IntN(4); i < n; i++ {
		if i > 0 {
			sb.WriteString(g.ws() + "," + g.ws())
		}
		sb.WriteString(g.value(depth))
	}
	sb.WriteString(g.ws() + "]")
	return sb.String()
}

func (g *docGen) member(depth int) string {
	name := genNames[g.rng.IntN(len(genNames))]
	var key string
	switch g.rng.IntN(10) {
	case 0:
		key = `"` + escapeAll(name) + `"`
	case 1:
		name = ""
		key = g.literal(g.text(3))
	default:
		key = `"` + name + `"`
	}
	var value string
	switch {
	case slices.Contains(genContainers, name) && g.rng.IntN(10) < 7 && depth < 4:
		value = g.object(depth + 1)
	case slices.Contains(genFields, name) && g.rng.IntN(20) < 16:
		value = g.literal(g.text(6))
	case slices.Contains(genFields, name) && g.rng.IntN(4) == 0:
		value = "null"
	default:
		value = g.value(depth)
	}
	return key + g.ws() + ":" + g.ws() + value
}

func (g *docGen) object(depth int) string {
	var sb strings.Builder
	sb.WriteString("{" + g.ws())
	for i, n := 0, g.rng.IntN(8); i < n; i++ {
		if i > 0 {
			sb.WriteString(g.ws() + "," + g.ws())
		}
		sb.WriteString(g.member(depth))
	}
	sb.WriteString(g.ws() + "}")
	return sb.String()
}

func (g *docGen) document() string {
	doc := g.object(0)
	if g.rng.IntN(10) == 0 {
		doc = g.value(0)
	}
	return g.ws() + doc + g.ws()
}

// fieldMember writes a member named after one of names, mostly with a string
// value, as the key fields of real payloads have.
func (g *docGen) fieldMember(names []string) string {
	name := names[g.rng.IntN(len(names))]
	key := `"` + name + `"`
	if g.rng.IntN(8) == 0 {
		key = `"` + escapeAll(name) + `"`
	}
	var value string
	switch r := g.rng.IntN(25); {
	case r < 20:
		value = g.literal(g.text(6))
	case r < 22:
		value = "null"
	default:
		value = g.value(3)
	}
	return key + g.ws() + ":" + g.ws() + value
}

// join writes members in random order as a JSON object.
func (g *docGen) join(members []string) string {
	g.rng.Shuffle(len(members), func(i, j int) { members[i], members[j] = members[j], members[i] })
	return "{" + g.ws() + strings.Join(members, g.ws()+","+g.ws()) + g.ws() + "}"
}

// targeted writes a document shaped like an event of the given type: the key
// fields in the right place, with random decoys and duplicates around them.
func (g *docGen) targeted(eventType string) string {
	spec := refSpecFor(eventType)
	var fields []string
	if g.rng.IntN(10) != 0 {
		fields = append(fields, g.fieldMember(spec.runID))
	}
	if spec.id != nil && g.rng.IntN(10) != 0 {
		fields = append(fields, g.fieldMember(spec.id))
	}
	if g.rng.IntN(8) == 0 {
		fields = append(fields, g.fieldMember(spec.runID)) // duplicate: the first one wins
	}
	for i, n := 0, g.rng.IntN(4); i < n; i++ {
		fields = append(fields, g.member(2))
	}
	if spec.container == nil {
		return g.ws() + g.join(fields) + g.ws()
	}
	top := []string{fmt.Sprintf("%q%s:%s%s", spec.container[g.rng.IntN(len(spec.container))], g.ws(), g.ws(), g.join(fields))}
	for i, n := 0, g.rng.IntN(3); i < n; i++ {
		top = append(top, g.member(1))
	}
	return g.ws() + g.join(top) + g.ws()
}

func TestKeyFromJSONMatchesReference(t *testing.T) {
	g := &docGen{rng: newRand(20)}
	types := keyedTypes()
	stats := map[string]*agreement{}
	for i := range 12000 {
		var doc string
		if i%2 == 0 {
			doc = g.targeted(types[(i/2)%len(types)])
		} else {
			doc = g.document()
		}
		if !json.Valid([]byte(doc)) {
			t.Fatalf("generator produced invalid JSON: %s", doc)
		}
		checkAgainstReference(t, []byte(doc), stats)
	}
	// The comparison is only meaningful if the generator reaches the interesting
	// outcomes: keys with both parts, other keys, and errors.
	for _, typ := range types {
		a := stats[typ]
		t.Logf("%-12s keys=%d (both parts set: %d) errors=%d", typ, a.keys, a.nonEmpty, a.errs)
		if typ == partition.TypeRunStart {
			if a.nonEmpty != 0 {
				t.Errorf("run.start produced an id")
			}
			continue
		}
		if a.nonEmpty < 100 || a.errs < 100 {
			t.Errorf("%s: generator is too weak: %+v", typ, *a)
		}
	}
}

func TestKeyFromJSONMatchesReferenceOnProtojson(t *testing.T) {
	for _, fx := range keyedFixtures {
		for _, run := range []string{"run-1", "run1", "é\"<"} {
			for _, id := range []string{"test-1", "run1-foo", "日\n"} {
				for _, data := range payloads(t, fx.typ, fx.build(run, id)) {
					checkAgainstReference(t, data, nil)
				}
			}
		}
	}
}

func FuzzKeyFromJSON(f *testing.F) {
	for _, tt := range handcrafted {
		f.Add([]byte(tt.json))
	}
	for _, fx := range keyedFixtures {
		for _, opts := range []protojson.MarshalOptions{{UseProtoNames: true}, {EmitUnpopulated: true}} {
			data, err := opts.Marshal(fx.build("run1", "run1-foo"))
			if err != nil {
				f.Fatal(err)
			}
			f.Add(data)
		}
	}
	for _, seed := range []string{``, `{`, `[]`, `1E700`, `{"test_case":{"retry_count":1E700,"id":"t","run_id":"r"}}`, `{"test_case":{"id":"\ud800","run_id":"\xff"}}`, "{\"id\":\"\xff\xfe\"}", `{"a":{"b":[{"c":"}"}]}}`} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, typ := range keyedTypes() {
			if _, err := partition.KeyFromJSON(typ, data); err != nil && !errors.Is(err, partition.ErrInvalidMessage) {
				t.Fatalf("%s: unexpected error kind: %v", typ, err)
			}
		}
		if json.Valid(data) {
			checkAgainstReference(t, data, nil)
		}
	})
}
