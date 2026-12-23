package sourceoutcome

import (
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"time"
)

func Decode(r io.Reader) (*Snapshot, error) {
	limited := &io.LimitedReader{R: r, N: MaxSnapshotBytes + 1}
	d := json.NewDecoder(limited)
	d.UseNumber()
	var s Snapshot
	err := decodeObject(d, []wireField{
		{"schema_version", &s.SchemaVersion},
		{"generation", &s.Generation},
		{"config_generation", &s.ConfigGeneration},
		{"started_at", &s.StartedAt},
		{"completed_at", &s.CompletedAt},
		{"complete", &s.Complete},
		{"source_count", &s.SourceCount},
		{"sources", &s.Sources},
	})
	if err != nil {
		return nil, err
	}
	_, err = d.Token()
	if limited.N == 0 {
		return nil, errors.New("source outcome: snapshot exceeds byte limit")
	}
	if !errors.Is(err, io.EOF) {
		return nil, errors.New("source outcome: trailing data or read failure")
	}
	if validationErr := Validate(&s); validationErr != nil {
		return nil, validationErr
	}
	s.StartedAt = s.StartedAt.UTC()
	s.CompletedAt = s.CompletedAt.UTC()
	return &s, nil
}

type wireField struct {
	name  string
	value any
}

func decodeObject(d *json.Decoder, fields []wireField) error {
	if err := expectDelimiter(d, '{'); err != nil {
		return err
	}
	var seen uint64
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return errors.New("source outcome: invalid object key")
		}
		key, ok := token.(string)
		if !ok {
			return errors.New("source outcome: invalid object key")
		}
		index := wireFieldIndex(fields, key)
		if index < 0 || index >= len(fields) {
			return errors.New("source outcome: unknown field")
		}
		bit := uint64(1) << index
		if seen&bit != 0 {
			return errors.New("source outcome: duplicate field")
		}
		seen |= bit
		if decodeErr := decodeField(d, fields[index].value); decodeErr != nil {
			return decodeErr
		}
	}
	if err := expectDelimiter(d, '}'); err != nil {
		return err
	}
	if seen != uint64(1)<<len(fields)-1 {
		return errors.New("source outcome: missing field")
	}
	return nil
}

func wireFieldIndex(fields []wireField, key string) int {
	for i := range fields {
		if fields[i].name == key {
			return i
		}
	}
	return -1
}

func decodeField(d *json.Decoder, dst any) error {
	if sources, ok := dst.(*[]SourceOutcome); ok {
		return decodeSources(d, sources)
	}
	return decodeScalar(d, dst)
}

func decodeScalar(d *json.Decoder, dst any) error {
	token, err := d.Token()
	if err != nil {
		return errors.New("source outcome: invalid field value")
	}
	switch value := dst.(type) {
	case *string:
		if text, ok := token.(string); ok {
			*value = text
			return nil
		}
	case *State:
		if text, ok := token.(string); ok {
			*value = State(text)
			return nil
		}
	case *bool:
		if flag, ok := token.(bool); ok {
			*value = flag
			return nil
		}
	case *int:
		if number, ok := token.(json.Number); ok {
			parsed, parseErr := strconv.ParseInt(string(number), 10, 0)
			if parseErr == nil {
				*value = int(parsed)
				return nil
			}
		}
	case *time.Time:
		if text, ok := token.(string); ok {
			parsed, parseErr := time.Parse(time.RFC3339Nano, text)
			if parseErr == nil {
				*value = parsed
				return nil
			}
		}
	}
	return errors.New("source outcome: invalid field type or value")
}

func decodeSources(d *json.Decoder, dst *[]SourceOutcome) error {
	if err := expectDelimiter(d, '['); err != nil {
		return err
	}
	*dst = []SourceOutcome{}
	for d.More() {
		var row SourceOutcome
		if err := decodeObject(d, []wireField{
			{"source_id", &row.SourceID},
			{"name", &row.Name},
			{"feed", &row.Feed},
			{"managed", &row.Managed},
			{"useful_nodes", &row.UsefulNodes},
			{"complete", &row.Complete},
			{"state", &row.State},
		}); err != nil {
			return err
		}
		*dst = append(*dst, row)
	}
	return expectDelimiter(d, ']')
}

func expectDelimiter(d *json.Decoder, want json.Delim) error {
	token, err := d.Token()
	if err != nil || token != want {
		return errors.New("source outcome: invalid JSON structure")
	}
	return nil
}
