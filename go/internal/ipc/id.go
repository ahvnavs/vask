package ipc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// IDKind identifies the polymorphic representation of a JSON-RPC 2.0 id field.
type IDKind uint8

const (
	// IDAbsent indicates the "id" field was omitted (e.g., notifications).
	IDAbsent IDKind = iota
	// IDNull indicates an explicit `"id": null` (e.g., parse/invalid-request error responses).
	IDNull
	// IDInt indicates an exact 64-bit signed integer id.
	IDInt
	// IDString indicates a string id.
	IDString
)

// RpcID represents a strict JSON-RPC 2.0 id (absent | null | int64 | string).
// Integers are parsed directly via strconv.ParseInt so they are never decoded as float64.
type RpcID struct {
	kind IDKind
	num  int64
	str  string
}

// IntID constructs an integer RpcID.
func IntID(v int64) RpcID {
	return RpcID{kind: IDInt, num: v}
}

// StringID constructs a string RpcID.
func StringID(v string) RpcID {
	return RpcID{kind: IDString, str: v}
}

// NullID constructs an explicit null RpcID.
func NullID() RpcID {
	return RpcID{kind: IDNull}
}

// Kind returns the IDKind of this RpcID.
func (id RpcID) Kind() IDKind { return id.kind }

// IsPresent reports whether the id field is present (null, int64, or string).
func (id RpcID) IsPresent() bool { return id.kind != IDAbsent }

// IsNull reports whether the id field is explicitly null.
func (id RpcID) IsNull() bool { return id.kind == IDNull }

// IsZero reports whether the id field is absent (used by encoding/json `omitzero`).
func (id RpcID) IsZero() bool { return id.kind == IDAbsent }

// Int64 returns the int64 value if Kind() == IDInt.
func (id RpcID) Int64() (int64, bool) {
	if id.kind != IDInt {
		return 0, false
	}
	return id.num, true
}

// String returns the string value if Kind() == IDString.
func (id RpcID) String() (string, bool) {
	if id.kind != IDString {
		return "", false
	}
	return id.str, true
}

// Equal reports whether two RpcID values have the same kind and value.
func (id RpcID) Equal(other RpcID) bool {
	if id.kind != other.kind {
		return false
	}
	switch id.kind {
	case IDAbsent, IDNull:
		return true
	case IDInt:
		return id.num == other.num
	case IDString:
		return id.str == other.str
	default:
		return false
	}
}

// MarshalJSON encodes RpcID to JSON. Absent IDs must be omitted via `json:"id,omitzero"`.
func (id RpcID) MarshalJSON() ([]byte, error) {
	switch id.kind {
	case IDAbsent:
		return nil, errors.New("cannot marshal absent RpcID without omitzero")
	case IDNull:
		return []byte("null"), nil
	case IDInt:
		return strconv.AppendInt(nil, id.num, 10), nil
	case IDString:
		return json.Marshal(id.str)
	default:
		return nil, fmt.Errorf("unknown RpcID kind %d", id.kind)
	}
}

// UnmarshalJSON decodes null, string, or exact int64 JSON values into RpcID.
// Floating-point numbers, booleans, arrays, and objects are rejected.
func (id *RpcID) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return errors.New("empty json-rpc id")
	}
	if bytes.Equal(trimmed, []byte("null")) {
		*id = NullID()
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return fmt.Errorf("invalid string json-rpc id: %w", err)
		}
		*id = StringID(s)
		return nil
	}
	if !isStrictJSONInteger(trimmed) {
		return fmt.Errorf("json-rpc id must be int64, string, or null; got %s", string(trimmed))
	}
	n, err := strconv.ParseInt(string(trimmed), 10, 64)
	if err != nil {
		return fmt.Errorf("json-rpc integer id out of int64 range: %w", err)
	}
	*id = IntID(n)
	return nil
}

func isStrictJSONInteger(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	start := 0
	if b[0] == '-' {
		start = 1
		if len(b) == 1 {
			return false
		}
	}
	// Reject leading zero on multi-digit integers per RFC 8259 (e.g. 01, -01).
	if len(b)-start > 1 && b[start] == '0' {
		return false
	}
	for i := start; i < len(b); i++ {
		if b[i] < '0' || b[i] > '9' {
			return false
		}
	}
	return true
}
