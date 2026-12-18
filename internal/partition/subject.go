package partition

import (
	"strconv"
	"strings"
)

// partitionTokens holds the subject token of every supported partition.
var partitionTokens = func() (t [MaxPartitions]string) {
	for p := range t {
		if p < 10 {
			t[p] = "p0" + strconv.Itoa(p)
		} else {
			t[p] = "p" + strconv.Itoa(p)
		}
	}
	return t
}()

// PartitionToken returns the subject token of partition p: "p" followed by at
// least two digits ("p07", "p63", "p123"). p must be in [0, MaxPartitions);
// other values are formatted as they are and never parse back.
func PartitionToken(p int) string {
	if p >= 0 && p < MaxPartitions {
		return partitionTokens[p]
	}
	return "p" + strconv.Itoa(p)
}

// Subject returns the subject of a keyed event or run.end marker in
// partition p: <prefix>.p07.test.begin. The prefix must not be empty.
func Subject(prefix string, p int, eventType string) string {
	return prefix + "." + PartitionToken(p) + "." + eventType
}

// LiveSubject returns the subject of a live event: <prefix>.live.stdout.
func LiveSubject(prefix, eventType string) string {
	return prefix + ".live." + eventType
}

// LegacySubject returns the subject of the unpartitioned scheme:
// <prefix>.test.begin.
func LegacySubject(prefix, eventType string) string {
	return prefix + "." + eventType
}

// FilterSubject returns the filter that selects every message of partition p:
// <prefix>.p07.>.
func FilterSubject(prefix string, p int) string {
	return prefix + "." + PartitionToken(p) + ".>"
}

// LegacyFilterSubjects returns the legacy subject of every event type, for
// the FilterSubjects of the durable consumer that drains the old scheme.
func LegacyFilterSubjects(prefix string) []string {
	subjects := make([]string, len(allTypes))
	for i, t := range allTypes {
		subjects[i] = LegacySubject(prefix, t)
	}
	return subjects
}

// Scheme identifies which of the three subject layouts a subject uses.
type Scheme int

const (
	// SchemeLegacy is <prefix>.<type>.
	SchemeLegacy Scheme = iota
	// SchemePartitioned is <prefix>.p<NN>.<type>.
	SchemePartitioned
	// SchemeLive is <prefix>.live.<type>.
	SchemeLive
)

func (s Scheme) String() string {
	switch s {
	case SchemeLegacy:
		return "legacy"
	case SchemePartitioned:
		return "partitioned"
	case SchemeLive:
		return "live"
	}
	return "unknown"
}

// ParsedSubject is the result of ParseSubject.
type ParsedSubject struct {
	Scheme    Scheme
	Partition int // -1 unless Scheme is SchemePartitioned
	EventType string
}

// ParseSubject is the inverse of Subject, LiveSubject and LegacySubject. It
// reports false for subjects outside the prefix, with an unknown event type
// (for example the dead-letter subject) or with a partition token that
// PartitionToken would not produce for a supported partition.
func ParseSubject(prefix, subject string) (ParsedSubject, bool) {
	n := len(prefix)
	if n == 0 || len(subject) <= n+1 || subject[:n] != prefix || subject[n] != '.' {
		return ParsedSubject{}, false
	}
	rest := subject[n+1:]

	if t, ok := strings.CutPrefix(rest, "live."); ok {
		if _, known := routeOf(t); known {
			return ParsedSubject{Scheme: SchemeLive, Partition: -1, EventType: t}, true
		}
		return ParsedSubject{}, false
	}
	if i := strings.IndexByte(rest, '.'); i > 0 {
		if p, ok := parsePartitionToken(rest[:i]); ok {
			t := rest[i+1:]
			if _, known := routeOf(t); known {
				return ParsedSubject{Scheme: SchemePartitioned, Partition: p, EventType: t}, true
			}
			return ParsedSubject{}, false
		}
	}
	if _, known := routeOf(rest); known {
		return ParsedSubject{Scheme: SchemeLegacy, Partition: -1, EventType: rest}, true
	}
	return ParsedSubject{}, false
}

// parsePartitionToken accepts exactly the tokens PartitionToken produces for
// partitions in [0, MaxPartitions): "p" and at least two digits, with no
// leading zeros beyond that.
func parsePartitionToken(tok string) (int, bool) {
	if len(tok) < 3 || tok[0] != 'p' || len(tok) > 3 && tok[1] == '0' {
		return 0, false
	}
	p := 0
	for i := 1; i < len(tok); i++ {
		c := tok[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		p = p*10 + int(c-'0')
		if p >= MaxPartitions {
			return 0, false
		}
	}
	return p, true
}
