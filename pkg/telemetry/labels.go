package telemetry

import (
	"strings"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const (
	// unknownLabel is reported for an empty label value.
	unknownLabel = "unknown"
	// otherLabel is reported for values outside a closed set and for
	// open-ended values beyond the cardinality cap.
	otherLabel = "other"

	// maxLabelValues bounds the number of distinct values of an open-ended
	// label (event type, operation name). Callers may feed values derived from
	// untrusted input, and every distinct value is a new time series.
	maxLabelValues = 128
	// maxLabelLen is the longest open-ended label value that is accepted.
	maxLabelLen = 128
)

// attrs is an attribute set pre-built into instrument options. Building the
// options once keeps the per-message recording path free of allocations.
type attrs struct {
	add []metric.AddOption
	rec []metric.RecordOption
}

func newAttrs(kv ...attribute.KeyValue) attrs {
	opt := metric.WithAttributeSet(attribute.NewSet(kv...))
	return attrs{add: []metric.AddOption{opt}, rec: []metric.RecordOption{opt}}
}

// enumAttrs maps a closed set of label values to pre-built attribute sets.
// Values outside the set share the otherLabel series.
type enumAttrs struct {
	values []string
	sets   []attrs // len(values)+1, the last element is otherLabel
}

func newEnumAttrs(key string, values []string, base ...attribute.KeyValue) enumAttrs {
	e := enumAttrs{values: values, sets: make([]attrs, 0, len(values)+1)}
	build := func(v string) attrs {
		kv := make([]attribute.KeyValue, 0, len(base)+1)
		kv = append(kv, base...)
		return newAttrs(append(kv, attribute.String(key, v))...)
	}
	for _, v := range values {
		e.sets = append(e.sets, build(v))
	}
	e.sets = append(e.sets, build(otherLabel))
	return e
}

func (e *enumAttrs) pick(v string) attrs {
	for i := range e.values {
		if e.values[i] == v {
			return e.sets[i]
		}
	}
	return e.sets[len(e.values)]
}

// enum describes one closed-set secondary label of a labelTable.
type enum struct {
	key    string
	values []string
}

// labelEntry holds the pre-built attribute sets of one primary label value.
type labelEntry struct {
	only attrs       // {primary}
	with []enumAttrs // {primary, enum[i]}
}

// labelTable interns the values of one open-ended primary label together with
// every combination of that value with the closed-set secondary labels.
//
// Lookups are lock-free: the table is replaced copy-on-write, which is cheap
// because it is capped at maxLabelValues entries and is only written the first
// time a value is seen.
type labelTable struct {
	key   string
	enums []enum

	entries atomic.Pointer[map[string]*labelEntry]
	mu      sync.Mutex // serialises inserts
	other   *labelEntry
	unknown *labelEntry
}

func newLabelTable(key string, enums ...enum) *labelTable {
	t := &labelTable{key: key, enums: enums}
	empty := map[string]*labelEntry{}
	t.entries.Store(&empty)
	t.other = t.build(otherLabel)
	t.unknown = t.build(unknownLabel)
	return t
}

func (t *labelTable) build(v string) *labelEntry {
	primary := attribute.String(t.key, v)
	e := &labelEntry{only: newAttrs(primary), with: make([]enumAttrs, len(t.enums))}
	for i, en := range t.enums {
		e.with[i] = newEnumAttrs(en.key, en.values, primary)
	}
	return e
}

// get returns the entry for v. An empty v is reported as unknownLabel whatever
// the size of the table; values that are too long or that exceed the
// cardinality cap are reported as otherLabel.
func (t *labelTable) get(v string) *labelEntry {
	if v == "" {
		return t.unknown
	}
	m := *t.entries.Load()
	if e, ok := m[v]; ok {
		return e
	}
	if len(m) >= maxLabelValues || len(v) > maxLabelLen {
		return t.other
	}
	return t.insert(v)
}

func (t *labelTable) insert(v string) *labelEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	cur := *t.entries.Load()
	if e, ok := cur[v]; ok {
		return e
	}
	if len(cur) >= maxLabelValues {
		return t.other
	}
	// The value may alias a large buffer owned by the caller.
	v = strings.Clone(v)
	e := t.build(v)
	next := make(map[string]*labelEntry, len(cur)+1)
	for k, ve := range cur {
		next[k] = ve
	}
	next[v] = e
	t.entries.Store(&next)
	return e
}
