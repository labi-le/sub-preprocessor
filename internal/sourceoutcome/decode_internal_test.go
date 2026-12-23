package sourceoutcome

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func snapshotJSON(t *testing.T) string {
	t.Helper()
	s := validSnapshot()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSnapshotDecodeStrict(t *testing.T) {
	valid := snapshotJSON(t)
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(valid), &root); err != nil {
		t.Fatal(err)
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(root["sources"], &rows); err != nil {
		t.Fatal(err)
	}
	testMissingSnapshotFields(t, valid, root, rows)
	cases := invalidSnapshotCases(valid, root)
	duplicate := validSnapshot()
	duplicate.Sources = append(duplicate.Sources, duplicate.Sources[0])
	duplicate.SourceCount = 2
	duplicateJSON, marshalErr := json.Marshal(duplicate)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	cases["duplicate IDs"] = string(duplicateJSON)
	for name, text := range cases {
		t.Run(name, func(t *testing.T) { rejectSnapshot(t, text) })
	}
	testValidSnapshotStates(t)
	t.Run("size boundary", func(t *testing.T) {
		padding := strings.Repeat(" ", MaxSnapshotBytes-len(valid))
		if _, err := Decode(io.MultiReader(strings.NewReader(valid), strings.NewReader(padding))); err != nil {
			t.Fatalf("exact ceiling rejected: %v", err)
		}
		rejectSnapshot(t, valid+padding+" ")
	})
	t.Run("read error", func(t *testing.T) {
		if s, err := Decode(io.MultiReader(strings.NewReader(valid), brokenReader{})); err == nil || s != nil {
			t.Fatal("read error accepted")
		}
	})
}

func rejectSnapshot(t *testing.T, text string) {
	t.Helper()
	if s, err := Decode(strings.NewReader(text)); err == nil || s != nil {
		t.Fatal("invalid wire document accepted")
	}
}

func replaceSnapshotField(text, key string, value json.RawMessage, replacement string) string {
	fragment := `"` + key + `":` + string(value)
	if replacement != "" {
		return strings.Replace(text, fragment, `"`+key+`":null`, 1)
	}
	changed := strings.Replace(text, fragment+",", "", 1)
	if changed == text {
		changed = strings.Replace(text, ","+fragment, "", 1)
	}
	return changed
}

func testMissingSnapshotFields(t *testing.T, valid string, root map[string]json.RawMessage, rows []map[string]json.RawMessage) {
	t.Helper()
	// Every field is mandatory, including false and empty values.
	for key, value := range root {
		for _, replacement := range []string{"", "null"} {
			t.Run("snapshot/"+key+"/"+replacement, func(t *testing.T) {
				rejectSnapshot(t, replaceSnapshotField(valid, key, value, replacement))
			})
		}
	}
	for key, value := range rows[0] {
		for _, replacement := range []string{"", "null"} {
			t.Run("row/"+key+"/"+replacement, func(t *testing.T) {
				row := string(root["sources"])
				changed := replaceSnapshotField(row, key, value, replacement)
				rejectSnapshot(t, strings.Replace(valid, row, changed, 1))
			})
		}
	}
}

func invalidSnapshotCases(valid string, root map[string]json.RawMessage) map[string]string {
	return map[string]string{
		"schema":                 strings.Replace(valid, `"schema_version":1`, `"schema_version":2`, 1),
		"duplicate root":         strings.Replace(valid, `{`, `{"complete":true,`, 1),
		"duplicate escaped root": strings.Replace(valid, `{`, `{"comple\u0074e":true,`, 1),
		"duplicate row":          strings.Replace(valid, `"name":"source"`, `"name":"source","name":"source"`, 1),
		"unknown root":           strings.Replace(valid, `{`, `{"extra":1,`, 1),
		"unknown row":            strings.Replace(valid, `"name":"source"`, `"name":"source","extra":{"x":1,"x":2}`, 1),
		"wrong case":             strings.Replace(valid, `"complete"`, `"Complete"`, 1),
		"count":                  strings.Replace(valid, `"source_count":1`, `"source_count":2`, 1),
		"negative count":         strings.Replace(valid, `"source_count":1`, `"source_count":-1`, 1),
		"negative useful":        strings.Replace(valid, `"useful_nodes":0`, `"useful_nodes":-1`, 1),
		"state":                  strings.Replace(valid, `"state":"zero"`, `"state":"other"`, 1),
		"incomplete snapshot":    strings.Replace(valid, `"complete":true`, `"complete":false`, 1),
		"string bool":            strings.Replace(valid, `"managed":false`, `"managed":"false"`, 1),
		"number name":            strings.Replace(valid, `"name":"source"`, `"name":1`, 1),
		"fraction count":         strings.Replace(valid, `"source_count":1`, `"source_count":1.5`, 1),
		"overflow count":         strings.Replace(valid, `"source_count":1`, `"source_count":999999999999999999999`, 1),
		"object field":           strings.Replace(valid, `"feed":""`, `"feed":{"x":1,"x":2}`, 1),
		"null row":               strings.Replace(valid, string(root["sources"]), `[null]`, 1),
		"object sources":         strings.Replace(valid, string(root["sources"]), `{}`, 1),
		"trailing document":      valid + ` {}`,
		"trailing null":          valid + ` null`,
		"trailing junk":          valid + ` x`,
		"truncated":              valid[:len(valid)-1],
		"null":                   `null`, "array": `[]`, "empty": ``,
	}
}

func testValidSnapshotStates(t *testing.T) {
	t.Helper()
	for _, state := range []State{Zero, Useful, Unknown} {
		s := validSnapshot()
		s.Sources[0].State = state
		if state != Zero {
			s.Sources[0].Complete = false
		}
		if state == Useful {
			s.Sources[0].UsefulNodes = 2
		}
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		got, err := Decode(strings.NewReader(string(b)))
		if err != nil {
			t.Fatalf("valid %s rejected: %v", state, err)
		}
		if got.Sources[0] != s.Sources[0] || !got.StartedAt.Equal(s.StartedAt) {
			t.Fatal("wire values changed")
		}
	}
}

func TestSnapshotDecodeScalarTokens(t *testing.T) {
	valid := snapshotJSON(t)
	for _, value := range []string{`1.0`, `1e0`, `"1"`, `true`, `null`, `[]`, `{}`, `9223372036854775808`} {
		t.Run("integer/"+value, func(t *testing.T) {
			text := strings.Replace(valid, `"source_count":1`, `"source_count":`+value, 1)
			if _, err := Decode(strings.NewReader(text)); err == nil {
				t.Fatal("non-integer or overflowing count accepted")
			}
		})
	}
	for _, value := range []string{`0`, `true`, `null`, `[]`, `{}`, `"not-a-time"`, `"2026-12-23"`} {
		t.Run("timestamp/"+value, func(t *testing.T) {
			text := strings.Replace(valid, `"started_at":"2026-12-23T01:00:00Z"`, `"started_at":`+value, 1)
			if _, err := Decode(strings.NewReader(text)); err == nil {
				t.Fatal("invalid timestamp accepted")
			}
		})
	}
	text := strings.Replace(valid, `2026-12-23T01:00:00Z`, `2026-12-23T02:00:00.123456789+01:00`, 1)
	got, err := Decode(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 23, 1, 0, 0, 123456789, time.UTC)
	if !got.StartedAt.Equal(want) || got.StartedAt.Location() != time.UTC {
		t.Fatal("timestamp lost precision or was not normalized")
	}
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, errors.New("read failure") }

func TestSnapshotRequiresStartedAt(t *testing.T) {
	valid := snapshotJSON(t)
	for name, text := range map[string]string{
		"absent":           strings.Replace(valid, `"started_at":"2026-12-23T01:00:00Z",`, "", 1),
		"zero":             strings.Replace(valid, `2026-12-23T01:00:00Z`, `0001-01-01T00:00:00Z`, 1),
		"after completion": strings.Replace(valid, `2026-12-23T01:00:00Z`, `2026-12-23T03:00:00Z`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Decode(strings.NewReader(text)); err == nil {
				t.Fatal("invalid start accepted")
			}
		})
	}
	for _, start := range []time.Time{{}, validSnapshot().CompletedAt.Add(time.Second)} {
		s := validSnapshot()
		s.StartedAt = start
		if Validate(&s) == nil {
			t.Fatal("invalid start accepted by Validate")
		}
	}
}
