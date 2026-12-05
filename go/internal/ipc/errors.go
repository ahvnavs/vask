package ipc

import (
	"encoding/json"
	"fmt"
)

// Standard JSON-RPC 2.0 error codes.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
)

// vask domain JSON-RPC 2.0 error codes defined in docs/SPEC-IPC.md.
const (
	CodeProtocolMismatch   = -32001
	CodeUnauthorizedPeer   = -32002
	CodeVaultLocked        = -32003
	CodeSessionNotFound    = -32004
	CodeInvalidCursor      = -32005
	CodeQueueFull          = -32006
	CodeProviderFailed     = -32010
	CodePolicyDenied       = -32011
	CodeSandboxUnavailable = -32020
	CodeSandboxPathDenied  = -32021
	CodePatchConflict      = -32022
	CodeExecCancelled      = -32023
	CodeTimeout            = -32024
	CodeFrameTooLarge      = -32025
)

// Canonical symbolic error names matching docs/SPEC-IPC.md and testdata/ipc/errors.ndjson.
const (
	ErrNameParseError         = "PARSE_ERROR"
	ErrNameInvalidRequest     = "INVALID_REQUEST"
	ErrNameMethodNotFound     = "METHOD_NOT_FOUND"
	ErrNameInvalidParams      = "INVALID_PARAMS"
	ErrNameInternalError      = "INTERNAL_ERROR"
	ErrNameProtocolMismatch   = "ERR_PROTOCOL_MISMATCH"
	ErrNameUnauthorizedPeer   = "ERR_UNAUTHORIZED_PEER"
	ErrNameVaultLocked        = "ERR_VAULT_LOCKED"
	ErrNameSessionNotFound    = "ERR_SESSION_NOT_FOUND"
	ErrNameInvalidCursor      = "ERR_INVALID_CURSOR"
	ErrNameQueueFull          = "ERR_QUEUE_FULL"
	ErrNameProviderFailed     = "ERR_PROVIDER_FAILED"
	ErrNamePolicyDenied       = "ERR_POLICY_DENIED"
	ErrNameSandboxUnavailable = "ERR_SANDBOX_UNAVAILABLE"
	ErrNameSandboxPathDenied  = "ERR_SANDBOX_PATH_DENIED"
	ErrNamePatchConflict      = "ERR_PATCH_CONFLICT"
	ErrNameExecCancelled      = "ERR_EXEC_CANCELLED"
	ErrNameTimeout            = "ERR_TIMEOUT"
	ErrNameFrameTooLarge      = "ERR_FRAME_TOO_LARGE"
)

// ErrorNameForCode returns the canonical symbolic error name for a JSON-RPC code.
func ErrorNameForCode(code int) (string, bool) {
	switch code {
	case CodeParseError:
		return ErrNameParseError, true
	case CodeInvalidRequest:
		return ErrNameInvalidRequest, true
	case CodeMethodNotFound:
		return ErrNameMethodNotFound, true
	case CodeInvalidParams:
		return ErrNameInvalidParams, true
	case CodeInternalError:
		return ErrNameInternalError, true
	case CodeProtocolMismatch:
		return ErrNameProtocolMismatch, true
	case CodeUnauthorizedPeer:
		return ErrNameUnauthorizedPeer, true
	case CodeVaultLocked:
		return ErrNameVaultLocked, true
	case CodeSessionNotFound:
		return ErrNameSessionNotFound, true
	case CodeInvalidCursor:
		return ErrNameInvalidCursor, true
	case CodeQueueFull:
		return ErrNameQueueFull, true
	case CodeProviderFailed:
		return ErrNameProviderFailed, true
	case CodePolicyDenied:
		return ErrNamePolicyDenied, true
	case CodeSandboxUnavailable:
		return ErrNameSandboxUnavailable, true
	case CodeSandboxPathDenied:
		return ErrNameSandboxPathDenied, true
	case CodePatchConflict:
		return ErrNamePatchConflict, true
	case CodeExecCancelled:
		return ErrNameExecCancelled, true
	case CodeTimeout:
		return ErrNameTimeout, true
	case CodeFrameTooLarge:
		return ErrNameFrameTooLarge, true
	default:
		return "", false
	}
}

// RPCError represents a JSON-RPC 2.0 error object.
// Data is kept as raw JSON to preserve exact integer types and arbitrary domain metadata.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// Error implements the Go error interface.
func (e *RPCError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("json-rpc error %d: %s", e.Code, e.Message)
}

// ErrorName extracts the "errorName" field from Data if present.
func (e *RPCError) ErrorName() string {
	if e == nil || len(e.Data) == 0 {
		return ""
	}
	var meta struct {
		ErrorName string `json:"errorName"`
	}
	if err := json.Unmarshal(e.Data, &meta); err != nil {
		return ""
	}
	return meta.ErrorName
}

// NewRPCError constructs an RPCError with an optional structured errorName payload.
func NewRPCError(code int, message string) *RPCError {
	name, ok := ErrorNameForCode(code)
	if !ok {
		return &RPCError{Code: code, Message: message}
	}
	raw, _ := json.Marshal(struct {
		ErrorName string `json:"errorName"`
	}{ErrorName: name})
	return &RPCError{
		Code:    code,
		Message: message,
		Data:    raw,
	}
}
