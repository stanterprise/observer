package search

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"time"
)

type cursor struct {
	Version     int     `json:"v"`
	Fingerprint string  `json:"f"`
	StartedAt   *string `json:"t"`
	ID          string  `json:"i"`
	Seen        int     `json:"n"`
}

func fingerprint(query *Query, sort []Sort, maxResults *int, constraints Constraints) (string, error) {
	payload := struct {
		Query      *Query      `json:"query"`
		Sort       []Sort      `json:"sort"`
		MaxResults *int        `json:"maxResults,omitempty"`
		Predicate  *Expression `json:"constraint,omitempty"`
		Context    string      `json:"context,omitempty"`
	}{Query: query, Sort: sort, MaxResults: maxResults, Predicate: constraints.Predicate, Context: constraints.Fingerprint}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("serialize search cursor context: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

func encodeCursor(fingerprint string, startedAt *time.Time, id string, seen int) (string, error) {
	value := cursor{Version: 2, Fingerprint: fingerprint, ID: id, Seen: seen}
	if startedAt != nil {
		formatted := startedAt.UTC().Format(time.RFC3339Nano)
		value.StartedAt = &formatted
	}
	payload, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("serialize search cursor: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(payload), nil
}

func decodeCursor(token, fingerprint string, sortedByStartTime bool) (*cursor, error) {
	if token == "" || len(token) > 4096 {
		return nil, ErrInvalidCursor
	}
	payload, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil, ErrInvalidCursor
	}
	var value cursor
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil ||
		value.Version != 2 || value.ID == "" || value.Fingerprint != fingerprint || value.Seen < 1 {
		return nil, ErrInvalidCursor
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, ErrInvalidCursor
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		return nil, ErrInvalidCursor
	}
	if sortedByStartTime {
		if _, ok := fields["t"]; !ok {
			return nil, ErrInvalidCursor
		}
	}
	if sortedByStartTime && value.StartedAt != nil {
		if _, err := time.Parse(time.RFC3339Nano, *value.StartedAt); err != nil {
			return nil, ErrInvalidCursor
		}
	}
	return &value, nil
}
