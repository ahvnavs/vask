package ipc

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

const (
	// JSONRPCVersion is the required JSON-RPC version string.
	JSONRPCVersion = "2.0"
	// ProtocolVersion is the current MAJOR.MINOR vask IPC protocol version.
	ProtocolVersion = "1.0"
	// MaxFrameBytes is the maximum permitted NDJSON frame size (16 MiB).
	MaxFrameBytes = 16 * 1024 * 1024
	// MaxOutputChunkBytes is the maximum exec.output payload chunk size (64 KiB).
	MaxOutputChunkBytes = 64 * 1024
)

// Sentinel framing errors.
var (
	ErrFrameTooLarge = errors.New("ipc frame exceeds 16 MiB limit")
	ErrInvalidFrame  = errors.New("invalid json-rpc 2.0 frame")
)

// FrameKind classifies a JSON-RPC 2.0 frame.
type FrameKind uint8

const (
	FrameInvalid FrameKind = iota
	FrameRequest
	FrameNotification
	FrameResponse
	FrameErrorResponse
)

// Frame represents any JSON-RPC 2.0 message on the wire.
type Frame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      RpcID           `json:"id,omitzero"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// NewRequest constructs a JSON-RPC 2.0 request frame with a non-null id.
func NewRequest(id RpcID, method string, params any) (*Frame, error) {
	if !id.IsPresent() || id.IsNull() {
		return nil, errors.New("request id must be non-null int64 or string")
	}
	if method == "" {
		return nil, errors.New("request method must not be empty")
	}
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, fmt.Errorf("marshal params: %w", err)
		}
		rawParams = b
	}
	return &Frame{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Method:  method,
		Params:  rawParams,
	}, nil
}

// NewNotification constructs a JSON-RPC 2.0 notification frame (no id).
func NewNotification(method string, params any) (*Frame, error) {
	if method == "" {
		return nil, errors.New("notification method must not be empty")
	}
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, fmt.Errorf("marshal params: %w", err)
		}
		rawParams = b
	}
	return &Frame{
		JSONRPC: JSONRPCVersion,
		Method:  method,
		Params:  rawParams,
	}, nil
}

// NewResponse constructs a JSON-RPC 2.0 success response frame.
func NewResponse(id RpcID, result any) (*Frame, error) {
	if !id.IsPresent() || id.IsNull() {
		return nil, errors.New("success response id must be non-null")
	}
	b, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("marshal result: %w", err)
	}
	return &Frame{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Result:  b,
	}, nil
}

// NewErrorResponse constructs a JSON-RPC 2.0 error response frame.
func NewErrorResponse(id RpcID, rpcErr *RPCError) (*Frame, error) {
	if !id.IsPresent() {
		return nil, errors.New("error response id must be present (may be null)")
	}
	if rpcErr == nil {
		return nil, errors.New("rpc error must not be nil")
	}
	return &Frame{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Error:   rpcErr,
	}, nil
}

// Classify validates structural JSON-RPC 2.0 invariants and returns the FrameKind.
func (f *Frame) Classify() (FrameKind, error) {
	if f == nil {
		return FrameInvalid, ErrInvalidFrame
	}
	if f.JSONRPC != JSONRPCVersion {
		return FrameInvalid, fmt.Errorf("%w: jsonrpc must be %q", ErrInvalidFrame, JSONRPCVersion)
	}
	if f.Method != "" {
		if f.Result != nil || f.Error != nil {
			return FrameInvalid, fmt.Errorf("%w: request/notification cannot carry result or error", ErrInvalidFrame)
		}
		if !f.ID.IsPresent() {
			return FrameNotification, nil
		}
		if f.ID.IsNull() {
			return FrameInvalid, fmt.Errorf("%w: request id cannot be null", ErrInvalidFrame)
		}
		return FrameRequest, nil
	}

	if f.Params != nil {
		return FrameInvalid, fmt.Errorf("%w: response cannot carry params", ErrInvalidFrame)
	}
	if !f.ID.IsPresent() {
		return FrameInvalid, fmt.Errorf("%w: response must carry id", ErrInvalidFrame)
	}
	hasResult := f.Result != nil
	hasError := f.Error != nil
	if hasResult == hasError {
		return FrameInvalid, fmt.Errorf("%w: response must carry exactly one of result or error", ErrInvalidFrame)
	}
	if hasError {
		return FrameErrorResponse, nil
	}
	if f.ID.IsNull() {
		return FrameInvalid, fmt.Errorf("%w: success response id cannot be null", ErrInvalidFrame)
	}
	return FrameResponse, nil
}

// UnmarshalFrame decodes a single JSON-RPC 2.0 frame and validates its structural classification.
func UnmarshalFrame(data []byte) (*Frame, FrameKind, error) {
	if len(data) > MaxFrameBytes {
		return nil, FrameInvalid, ErrFrameTooLarge
	}
	var f Frame
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, FrameInvalid, err
	}
	kind, err := f.Classify()
	if err != nil {
		return nil, FrameInvalid, err
	}
	return &f, kind, nil
}

// MarshalNDJSON encodes a validated frame as compact single-line JSON terminated by '\n'.
func MarshalNDJSON(f *Frame) ([]byte, error) {
	if _, err := f.Classify(); err != nil {
		return nil, err
	}
	b, err := json.Marshal(f)
	if err != nil {
		return nil, err
	}
	if bytes.IndexByte(b, '\n') >= 0 || bytes.IndexByte(b, '\r') >= 0 {
		return nil, fmt.Errorf("%w: unescaped newline in JSON payload", ErrInvalidFrame)
	}
	if len(b)+1 > MaxFrameBytes {
		return nil, ErrFrameTooLarge
	}
	return append(b, '\n'), nil
}

// NDJSONReader reads bounded NDJSON frames from an io.Reader.
type NDJSONReader struct {
	r        *bufio.Reader
	maxBytes int
}

// NewNDJSONReader constructs an NDJSONReader enforcing MaxFrameBytes per line.
func NewNDJSONReader(r io.Reader) *NDJSONReader {
	return &NDJSONReader{
		r:        bufio.NewReaderSize(r, 64*1024),
		maxBytes: MaxFrameBytes,
	}
}

// ReadLine reads a single '\n'-terminated line (without trailing '\n') up to maxBytes.
func (nr *NDJSONReader) ReadLine() ([]byte, error) {
	var line []byte
	for {
		frag, err := nr.r.ReadSlice('\n')
		if len(line)+len(frag) > nr.maxBytes {
			// Drain to next newline if buffer full so caller can handle ErrFrameTooLarge cleanly.
			if errors.Is(err, bufio.ErrBufferFull) {
				nr.drainLine()
			}
			return nil, ErrFrameTooLarge
		}
		line = append(line, frag...)
		if err == nil {
			// Strip trailing '\n' (and optional '\r' if present).
			line = bytes.TrimSuffix(line, []byte("\n"))
			line = bytes.TrimSuffix(line, []byte("\r"))
			return line, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(line) == 0 {
				return nil, io.EOF
			}
			return bytes.TrimSuffix(line, []byte("\r")), nil
		}
		return nil, err
	}
}

func (nr *NDJSONReader) drainLine() {
	for {
		_, err := nr.r.ReadSlice('\n')
		if !errors.Is(err, bufio.ErrBufferFull) {
			return
		}
	}
}

// ReadFrame reads and classifies the next NDJSON frame, skipping empty lines.
func (nr *NDJSONReader) ReadFrame() (*Frame, FrameKind, error) {
	for {
		line, err := nr.ReadLine()
		if err != nil {
			return nil, FrameInvalid, err
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		return UnmarshalFrame(line)
	}
}

// NDJSONWriter writes compact single-line NDJSON frames safely under a mutex.
type NDJSONWriter struct {
	mu sync.Mutex
	w  io.Writer
}

// NewNDJSONWriter constructs a thread-safe NDJSONWriter.
func NewNDJSONWriter(w io.Writer) *NDJSONWriter {
	return &NDJSONWriter{w: w}
}

// WriteFrame serializes and writes a single NDJSON frame.
func (nw *NDJSONWriter) WriteFrame(f *Frame) error {
	line, err := MarshalNDJSON(f)
	if err != nil {
		return err
	}
	nw.mu.Lock()
	defer nw.mu.Unlock()
	_, err = nw.w.Write(line)
	return err
}
