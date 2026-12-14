package ipc

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func testdataDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join("..", "..", "..", "testdata", "ipc")
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("locate testdata/ipc at %s: %v", dir, err)
	}
	return dir
}

// normalizeJSON decodes arbitrary JSON using UseNumber() so exact integer vs float
// distinctions and object key order are preserved for semantic comparison.
func normalizeJSON(t *testing.T, raw []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decode json for semantic comparison: %v\nraw=%s", err, string(raw))
	}
	return v
}

func assertSemanticJSONEqual(t *testing.T, got, want []byte, label string) {
	t.Helper()
	gotNorm := normalizeJSON(t, got)
	wantNorm := normalizeJSON(t, want)
	if !reflect.DeepEqual(gotNorm, wantNorm) {
		t.Fatalf("%s semantic JSON mismatch:\nGOT:  %s\nWANT: %s", label, string(got), string(want))
	}
}

func TestGoldenJSONFixtures(t *testing.T) {
	dir := testdataDir(t)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read testdata/ipc: %v", err)
	}

	var jsonFiles []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			jsonFiles = append(jsonFiles, entry.Name())
		}
	}
	if len(jsonFiles) != 22 {
		t.Fatalf("expected 22 .json fixtures in testdata/ipc, found %d: %v", len(jsonFiles), jsonFiles)
	}

	for _, name := range jsonFiles {
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("read %s: %v", name, err)
			}

			frame, kind, err := UnmarshalFrame(raw)
			if err != nil {
				t.Fatalf("UnmarshalFrame(%s): %v", name, err)
			}

			var rebuilt *Frame
			switch name {
			case "initialize_client.request.json":
				assertKind(t, kind, FrameRequest)
				var p InitializeClientParams
				mustUnmarshalStrict(t, frame.Params, &p)
				rebuilt, err = NewRequest(frame.ID, frame.Method, p)
			case "initialize_client.response.json":
				assertKind(t, kind, FrameResponse)
				var r InitializeClientResult
				mustUnmarshalStrict(t, frame.Result, &r)
				rebuilt, err = NewResponse(frame.ID, r)
			case "initialize_runner.request.json":
				assertKind(t, kind, FrameRequest)
				var p InitializeRunnerParams
				mustUnmarshalStrict(t, frame.Params, &p)
				rebuilt, err = NewRequest(frame.ID, frame.Method, p)
			case "initialize_runner.response.json", "initialize_runner_degraded.response.json":
				assertKind(t, kind, FrameResponse)
				var r InitializeRunnerResult
				mustUnmarshalStrict(t, frame.Result, &r)
				if name == "initialize_runner.response.json" && r.DegradedReason != nil {
					t.Fatalf("expected degradedReason == nil, got %q", *r.DegradedReason)
				}
				rebuilt, err = NewResponse(frame.ID, r)
			case "fs_list.request.json":
				assertKind(t, kind, FrameRequest)
				var p FSListParams
				mustUnmarshalStrict(t, frame.Params, &p)
				rebuilt, err = NewRequest(frame.ID, frame.Method, p)
			case "fs_list.response.json":
				assertKind(t, kind, FrameResponse)
				var r FSListResult
				mustUnmarshalStrict(t, frame.Result, &r)
				rebuilt, err = NewResponse(frame.ID, r)
			case "fs_read.request.json":
				assertKind(t, kind, FrameRequest)
				var p FSReadParams
				mustUnmarshalStrict(t, frame.Params, &p)
				rebuilt, err = NewRequest(frame.ID, frame.Method, p)
			case "fs_read.response.json":
				assertKind(t, kind, FrameResponse)
				var r FSReadResult
				mustUnmarshalStrict(t, frame.Result, &r)
				rebuilt, err = NewResponse(frame.ID, r)
			case "fs_search.request.json":
				assertKind(t, kind, FrameRequest)
				var p FSSearchParams
				mustUnmarshalStrict(t, frame.Params, &p)
				rebuilt, err = NewRequest(frame.ID, frame.Method, p)
			case "fs_search.response.json":
				assertKind(t, kind, FrameResponse)
				var r FSSearchResult
				mustUnmarshalStrict(t, frame.Result, &r)
				rebuilt, err = NewResponse(frame.ID, r)
			case "fs_patch.request.json":
				assertKind(t, kind, FrameRequest)
				var p FSPatchParams
				mustUnmarshalStrict(t, frame.Params, &p)
				for _, op := range p.Operations {
					if verr := op.Validate(); verr != nil {
						t.Fatalf("op.Validate(): %v", verr)
					}
				}
				rebuilt, err = NewRequest(frame.ID, frame.Method, p)
			case "fs_patch.response.json":
				assertKind(t, kind, FrameResponse)
				var r FSPatchResult
				mustUnmarshalStrict(t, frame.Result, &r)
				if len(r.Files) != 4 || r.Files[3].NewSHA256 != nil {
					t.Fatalf("expected 4th file (delete) to have explicit null newSha256")
				}
				rebuilt, err = NewResponse(frame.ID, r)
			case "exec_run.request.json":
				assertKind(t, kind, FrameRequest)
				var p ExecRunParams
				mustUnmarshalStrict(t, frame.Params, &p)
				rebuilt, err = NewRequest(frame.ID, frame.Method, p)
			case "exec_run.response.json":
				assertKind(t, kind, FrameResponse)
				var r ExecRunResult
				mustUnmarshalStrict(t, frame.Result, &r)
				if r.ExitCode == nil || *r.ExitCode != 0 || r.Signal != nil {
					t.Fatalf("unexpected exitCode/signal in exec_run.response.json: %+v", r)
				}
				rebuilt, err = NewResponse(frame.ID, r)
			case "exec_run_signaled.response.json":
				assertKind(t, kind, FrameResponse)
				var r ExecRunResult
				mustUnmarshalStrict(t, frame.Result, &r)
				if r.ExitCode != nil || r.Signal == nil || *r.Signal != "SIGKILL" {
					t.Fatalf("unexpected exitCode/signal in exec_run_signaled.response.json: %+v", r)
				}
				rebuilt, err = NewResponse(frame.ID, r)
			case "exec_output_utf8.notification.json", "exec_output_base64.notification.json", "exec_run_timeout.notification.json":
				assertKind(t, kind, FrameNotification)
				if frame.ID.IsPresent() {
					t.Fatalf("notification must not have id")
				}
				var p ExecOutputParams
				mustUnmarshalStrict(t, frame.Params, &p)
				rebuilt, err = NewNotification(frame.Method, p)
			case "fs_patch_conflict.response.json":
				assertKind(t, kind, FrameKind(4))
				rebuilt = frame
			case "exec_cancel.request.json":
				assertKind(t, kind, FrameRequest)
				if s, ok := frame.ID.String(); !ok || s != "req-cancel-1" {
					t.Fatalf("expected string id req-cancel-1, got %+v", frame.ID)
				}
				var p ExecCancelParams
				mustUnmarshalStrict(t, frame.Params, &p)
				rebuilt, err = NewRequest(frame.ID, frame.Method, p)
			case "exec_cancel.response.json":
				assertKind(t, kind, FrameResponse)
				var r ExecCancelResult
				mustUnmarshalStrict(t, frame.Result, &r)
				rebuilt, err = NewResponse(frame.ID, r)
			default:
				t.Fatalf("unhandled fixture %s", name)
			}
			if err != nil {
				t.Fatalf("rebuild frame for %s: %v", name, err)
			}

			encoded, err := MarshalNDJSON(rebuilt)
			if err != nil {
				t.Fatalf("MarshalNDJSON(%s): %v", name, err)
			}
			if !bytes.HasSuffix(encoded, []byte("\n")) {
				t.Fatalf("%s NDJSON output missing trailing newline", name)
			}
			trimmed := bytes.TrimSuffix(encoded, []byte("\n"))
			if bytes.ContainsAny(trimmed, "\r\n") {
				t.Fatalf("%s NDJSON output contains embedded newline", name)
			}
			assertSemanticJSONEqual(t, trimmed, raw, name)

			// Verify explicit null keys survive round-trip in JSON output.
			verifyExplicitNullKeys(t, name, trimmed)
		})
	}
}

func verifyExplicitNullKeys(t *testing.T, name string, raw []byte) {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("unmarshal top-level map: %v", err)
	}
	switch name {
	case "initialize_runner.response.json":
		var res map[string]json.RawMessage
		_ = json.Unmarshal(top["result"], &res)
		if string(res["degradedReason"]) != "null" {
			t.Fatalf("expected explicit degradedReason:null, got %q", string(res["degradedReason"]))
		}
	case "exec_run.response.json":
		var res map[string]json.RawMessage
		_ = json.Unmarshal(top["result"], &res)
		if string(res["signal"]) != "null" {
			t.Fatalf("expected explicit signal:null, got %q", string(res["signal"]))
		}
	case "exec_run_signaled.response.json":
		var res map[string]json.RawMessage
		_ = json.Unmarshal(top["result"], &res)
		if string(res["exitCode"]) != "null" {
			t.Fatalf("expected explicit exitCode:null, got %q", string(res["exitCode"]))
		}
	case "fs_patch.response.json":
		var res struct {
			Files []map[string]json.RawMessage `json:"files"`
		}
		_ = json.Unmarshal(top["result"], &res)
		if string(res.Files[3]["newSha256"]) != "null" {
			t.Fatalf("expected explicit newSha256:null on delete, got %q", string(res.Files[3]["newSha256"]))
		}
	case "exec_output_utf8.notification.json", "exec_output_base64.notification.json":
		if _, hasID := top["id"]; hasID {
			t.Fatalf("notification must not contain id key")
		}
	}
}

func TestGoldenErrorsNDJSON(t *testing.T) {
	dir := testdataDir(t)
	f, err := os.Open(filepath.Join(dir, "errors.ndjson"))
	if err != nil {
		t.Fatalf("open errors.ndjson: %v", err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	lineCount := 0
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		lineCount++

		frame, kind, err := UnmarshalFrame(line)
		if err != nil {
			t.Fatalf("line %d: UnmarshalFrame: %v", lineCount, err)
		}
		assertKind(t, kind, FrameErrorResponse)

		expectedName, ok := ErrorNameForCode(frame.Error.Code)
		if !ok {
			t.Fatalf("line %d: unknown error code %d", lineCount, frame.Error.Code)
		}
		if gotName := frame.Error.ErrorName(); gotName != expectedName {
			t.Fatalf("line %d: errorName=%q, want %q", lineCount, gotName, expectedName)
		}

		if lineCount <= 2 {
			if !frame.ID.IsNull() {
				t.Fatalf("line %d: expected explicit null id, got %+v", lineCount, frame.ID)
			}
		} else {
			if _, ok := frame.ID.Int64(); !ok {
				t.Fatalf("line %d: expected int64 id, got %+v", lineCount, frame.ID)
			}
		}

		rebuilt, err := NewErrorResponse(frame.ID, frame.Error)
		if err != nil {
			t.Fatalf("line %d: NewErrorResponse: %v", lineCount, err)
		}
		encoded, err := MarshalNDJSON(rebuilt)
		if err != nil {
			t.Fatalf("line %d: MarshalNDJSON: %v", lineCount, err)
		}
		assertSemanticJSONEqual(t, bytes.TrimSuffix(encoded, []byte("\n")), line, "errors.ndjson")
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan errors.ndjson: %v", err)
	}
	if lineCount != 19 {
		t.Fatalf("expected 19 lines in errors.ndjson, got %d", lineCount)
	}
}

func TestClientDaemonGoldenNDJSON(t *testing.T) {
	dir := testdataDir(t)
	f, err := os.Open(filepath.Join(dir, "client", "frames.ndjson"))
	if err != nil {
		t.Fatalf("open client/frames.ndjson: %v", err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	lineCount := 0
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		lineCount++

		frame, kind, err := UnmarshalFrame(line)
		if err != nil {
			t.Fatalf("line %d: UnmarshalFrame: %v", lineCount, err)
		}

		var rebuilt *Frame
		switch lineCount {
		case 1:
			assertKind(t, kind, FrameRequest)
			var p AuthStatusParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 2:
			assertKind(t, kind, FrameResponse)
			var r AuthStatusResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 3:
			assertKind(t, kind, FrameRequest)
			var p AuthLockParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 4:
			assertKind(t, kind, FrameResponse)
			var r AuthLockResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 5:
			assertKind(t, kind, FrameRequest)
			var p AuthUnlockParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 6:
			assertKind(t, kind, FrameResponse)
			var r AuthUnlockResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 7:
			assertKind(t, kind, FrameRequest)
			var p SecretSetParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 8:
			assertKind(t, kind, FrameResponse)
			var r SecretSetResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 9:
			assertKind(t, kind, FrameRequest)
			var p SessionCreateParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 10:
			assertKind(t, kind, FrameResponse)
			var r SessionCreateResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 11:
			assertKind(t, kind, FrameRequest)
			var p SessionListParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 12:
			assertKind(t, kind, FrameResponse)
			var r SessionListResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 13:
			assertKind(t, kind, FrameRequest)
			var p SessionAttachParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 14:
			assertKind(t, kind, FrameResponse)
			var r SessionAttachResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 15:
			assertKind(t, kind, FrameRequest)
			var p SessionDetachParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 16:
			assertKind(t, kind, FrameResponse)
			var r SessionDetachResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 17:
			assertKind(t, kind, FrameRequest)
			var p TurnSubmitParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 18:
			assertKind(t, kind, FrameResponse)
			var r TurnSubmitResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 19:
			assertKind(t, kind, FrameRequest)
			var p TurnCancelParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 20:
			assertKind(t, kind, FrameResponse)
			var r TurnCancelResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 21:
			assertKind(t, kind, FrameRequest)
			var p ApprovalDecideParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 22:
			assertKind(t, kind, FrameResponse)
			var r ApprovalDecideResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 23:
			assertKind(t, kind, FrameNotification)
			var p EventEmittedParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewNotification(frame.Method, p)
		case 24:
			assertKind(t, kind, FrameNotification)
			var p DaemonHeartbeatParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewNotification(frame.Method, p)
		case 25:
			assertKind(t, kind, FrameRequest)
			var p ModelsListParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 26:
			assertKind(t, kind, FrameResponse)
			var r ModelsListResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 27:
			assertKind(t, kind, FrameRequest)
			var p SessionCompactParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 28:
			assertKind(t, kind, FrameResponse)
			var r SessionCompactResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 29:
			assertKind(t, kind, FrameRequest)
			var p SessionDiffParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 30:
			assertKind(t, kind, FrameResponse)
			var r SessionDiffResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 31, 59:
			assertKind(t, kind, FrameRequest)
			var p SessionRewindParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 32, 60:
			assertKind(t, kind, FrameResponse)
			var r SessionRewindResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 33:
			assertKind(t, kind, FrameRequest)
			var p MCPListParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 34:
			assertKind(t, kind, FrameResponse)
			var r MCPListResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 35:
			assertKind(t, kind, FrameRequest)
			var p MCPReloadParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 36:
			assertKind(t, kind, FrameResponse)
			var r MCPReloadResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 37:
			assertKind(t, kind, FrameRequest)
			var p WebStatusParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 38:
			assertKind(t, kind, FrameResponse)
			var r WebStatusResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 39:
			assertKind(t, kind, FrameRequest)
			var p WebEnsureParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 40:
			assertKind(t, kind, FrameResponse)
			var r WebEnsureResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 41:
			assertKind(t, kind, FrameRequest)
			var p SubagentListParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 42:
			assertKind(t, kind, FrameResponse)
			var r SubagentListResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 43:
			assertKind(t, kind, FrameRequest)
			var p SubagentCancelParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 44:
			assertKind(t, kind, FrameResponse)
			var r SubagentCancelResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 45:
			assertKind(t, kind, FrameRequest)
			var p ScheduleCreateParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 46:
			assertKind(t, kind, FrameResponse)
			var r ScheduleCreateResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 47:
			assertKind(t, kind, FrameRequest)
			var p ScheduleListParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 48:
			assertKind(t, kind, FrameResponse)
			var r ScheduleListResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 49:
			assertKind(t, kind, FrameRequest)
			var p ScheduleToggleParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 50:
			assertKind(t, kind, FrameResponse)
			var r ScheduleToggleResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 51:
			assertKind(t, kind, FrameRequest)
			var p ScheduleDeleteParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 52:
			assertKind(t, kind, FrameResponse)
			var r ScheduleDeleteResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 53:
			assertKind(t, kind, FrameRequest)
			var p ScheduleRunNowParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 54:
			assertKind(t, kind, FrameResponse)
			var r ScheduleRunNowResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 55:
			assertKind(t, kind, FrameRequest)
			var p TurnSubmitParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 56:
			assertKind(t, kind, FrameResponse)
			var r TurnSubmitResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		case 57:
			assertKind(t, kind, FrameRequest)
			var p SessionExportParams
			mustUnmarshalStrict(t, frame.Params, &p)
			rebuilt, err = NewRequest(frame.ID, frame.Method, p)
		case 58:
			assertKind(t, kind, FrameResponse)
			var r SessionExportResult
			mustUnmarshalStrict(t, frame.Result, &r)
			rebuilt, err = NewResponse(frame.ID, r)
		default:
			t.Fatalf("unexpected line %d", lineCount)
		}
		if err != nil {
			t.Fatalf("line %d: rebuild frame: %v", lineCount, err)
		}
		encoded, err := MarshalNDJSON(rebuilt)
		if err != nil {
			t.Fatalf("line %d: MarshalNDJSON: %v", lineCount, err)
		}
		assertSemanticJSONEqual(t, bytes.TrimSuffix(encoded, []byte("\n")), line, "client/frames.ndjson")
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan client/frames.ndjson: %v", err)
	}
	if lineCount != 60 {
		t.Fatalf("expected 60 lines in client/frames.ndjson, got %d", lineCount)
	}
}

func TestRpcIDStrictPolymorphism(t *testing.T) {
	// Integer > 2^53 must survive without float64 precision loss.
	const bigID int64 = 9007199254740993
	raw := []byte(`{"jsonrpc":"2.0","id":9007199254740993,"method":"runner.ping","params":{}}`)
	frame, kind, err := UnmarshalFrame(raw)
	if err != nil {
		t.Fatalf("UnmarshalFrame: %v", err)
	}
	if kind != FrameRequest {
		t.Fatalf("kind=%v, want FrameRequest", kind)
	}
	got, ok := frame.ID.Int64()
	if !ok || got != bigID {
		t.Fatalf("got int64 id=%d (ok=%v), want %d", got, ok, bigID)
	}

	// Reject float, leading zero, plus sign, boolean, object.
	invalidIDs := []string{`1.5`, `1e2`, `01`, `+1`, `true`, `{}`, `[]`}
	for _, rawID := range invalidIDs {
		var id RpcID
		if err := json.Unmarshal([]byte(rawID), &id); err == nil {
			t.Fatalf("expected error unmarshaling invalid RpcID %s", rawID)
		}
	}
}

func TestNDJSONReaderFrameLimit(t *testing.T) {
	oversized := bytes.Repeat([]byte("a"), MaxFrameBytes+10)
	oversized = append(oversized, '\n')
	reader := NewNDJSONReader(bytes.NewReader(oversized))
	_, _, err := reader.ReadFrame()
	if !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("expected ErrFrameTooLarge, got %v", err)
	}
}

func assertKind(t *testing.T, got, want FrameKind) {
	t.Helper()
	if got != want {
		t.Fatalf("frame kind = %v, want %v", got, want)
	}
}

func mustUnmarshalStrict(t *testing.T, raw json.RawMessage, dst any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		t.Fatalf("strict decode into %T failed: %v\nraw=%s", dst, err, string(raw))
	}
}

func TestLifecycleGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(testdataDir(t), "client", "lifecycle.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"subagent.started", "subagent.approval_needed", "subagent.approval_resolved", "subagent.completed", "subagent.failed", "subagent.cancelled", "schedule.triggered", "schedule.status", "session.file_rewound"}
	lines := bytes.Split(bytes.TrimSpace(raw), []byte("\n"))
	if len(lines) != len(want) {
		t.Fatal("missing lifecycle fixtures")
	}
	for i, line := range lines {
		frame, kind, err := UnmarshalFrame(line)
		if err != nil || kind != FrameNotification || frame.Method != "event.emitted" {
			t.Fatalf("bad notification %d: %v", i, err)
		}
		var ev EventEmittedParams
		mustUnmarshalStrict(t, frame.Params, &ev)
		var fields map[string]any
		if json.Unmarshal(ev.Payload, &fields) != nil || ev.Type != want[i] || ev.SessionID == "" || ev.Seq <= 0 {
			t.Fatalf("invalid event %+v", ev)
		}
		if strings.HasPrefix(ev.Type, "subagent.") && (fields["subagentId"] == nil || fields["childSessionId"] == nil) {
			t.Fatal(ev.Type)
		}
		if strings.HasPrefix(ev.Type, "schedule.") && fields["scheduleId"] == nil {
			t.Fatal(ev.Type)
		}
		rebuilt, err := NewNotification(frame.Method, ev)
		if err != nil {
			t.Fatal(err)
		}
		data, err := MarshalNDJSON(rebuilt)
		if err != nil {
			t.Fatal(err)
		}
		assertSemanticJSONEqual(t, data, line, ev.Type)
	}
}
