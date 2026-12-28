package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Record says what a name stands for. The record of a deleted object stays, so
// that its version never goes back.
type Record struct {
	Name     string    `json:"name"`
	Deleted  bool      `json:"deleted,omitempty"`
	Hash     Hash      `json:"hash,omitzero"`
	Size     int64     `json:"size"`
	Type     string    `json:"type,omitempty"`
	Version  uint64    `json:"version"` // Goes up by 1 with every change, starting at 1
	Modified time.Time `json:"modified"`
}

// A record file is one JSON object of a fixed shape:
//
//	{"sha256":"<hash of the record>","record":<record>}
//
// The hash covers the bytes of the record as they are in the file, not what they
// decode to, so that every changed byte shows and that a later Go version may
// encode JSON in another way.
const (
	recordStart  = `{"sha256":"`
	recordMiddle = `","record":`
	recordEnd    = "}\n"
)

func encodeRecord(record Record) ([]byte, error) {
	body, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("failed to encode record: %w", err)
	}
	return fmt.Appendf(nil, "%s%s%s%s%s", recordStart, Hash(sha256.Sum256(body)), recordMiddle, body, recordEnd), nil
}

// decodeRecord returns the record in the bytes of its file, or an error if they
// are not exactly what encodeRecord wrote.
func decodeRecord(data []byte) (Record, error) {
	rest, hasStart := bytes.CutPrefix(data, []byte(recordStart))
	hash, rest, hasMiddle := bytes.Cut(rest, []byte(recordMiddle))
	body, hasEnd := bytes.CutSuffix(rest, []byte(recordEnd))
	if !hasStart || !hasMiddle || !hasEnd {
		return Record{}, errors.New("it is not a record")
	}
	if Hash(sha256.Sum256(body)).String() != string(hash) {
		return Record{}, errors.New("its contents do not match its hash")
	}

	var record Record
	if err := json.Unmarshal(body, &record); err != nil {
		return Record{}, fmt.Errorf("failed to decode it: %w", err)
	}
	// Not ValidateName: a rule that is added there must not turn stored records
	// into damaged ones
	if record.Version == 0 || record.Size < 0 || record.Deleted != (record.Hash == Hash{}) {
		return Record{}, errors.New("its fields contradict each other")
	}
	return record, nil
}
