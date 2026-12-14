use serde::Serialize;
use serde::de::DeserializeOwned;
use serde_json::Value;
use std::fs;
use std::io::Cursor;
use std::path::PathBuf;
use vask_runner::ipc::*;
use vask_runner::server::RunnerServer;
use vask_sandbox::{SandboxCapabilities, SandboxProbe};

fn testdata_dir() -> PathBuf {
    PathBuf::from(env!("CARGO_MANIFEST_DIR"))
        .join("..")
        .join("..")
        .join("..")
        .join("testdata")
        .join("ipc")
}

fn round_trip_typed<T>(val: &Value) -> Value
where
    T: DeserializeOwned + Serialize,
{
    let typed: T = serde_json::from_value(val.clone()).expect("deserialize typed IPC payload");
    serde_json::to_value(&typed).expect("re-serialize typed IPC payload")
}

#[test]
fn golden_json_fixtures_round_trip() {
    let dir = testdata_dir();
    let mut files: Vec<String> = fs::read_dir(&dir)
        .expect("read testdata/ipc")
        .filter_map(|e| e.ok())
        .filter(|e| e.path().extension().and_then(|s| s.to_str()) == Some("json"))
        .map(|e| e.file_name().to_string_lossy().into_owned())
        .collect();
    files.sort();

    assert_eq!(files.len(), 22, "expected 22 .json fixtures: {files:?}");

    for name in &files {
        let raw = fs::read(dir.join(name)).expect("read fixture");
        let original: Value = serde_json::from_slice(&raw).expect("parse original JSON");
        let (frame, kind) = decode_frame_bytes(&raw).expect("decode_frame_bytes");

        let rebuilt = match name.as_str() {
            "initialize_client.request.json" => {
                assert_eq!(kind, FrameKind::Request);
                let p = round_trip_typed::<InitializeClientParams>(
                    frame.params.as_ref().expect("params"),
                );
                Frame::request(frame.id, frame.method.unwrap(), Some(p)).unwrap()
            }
            "initialize_client.response.json" => {
                assert_eq!(kind, FrameKind::Response);
                let r = round_trip_typed::<InitializeClientResult>(
                    frame.result.as_ref().expect("result"),
                );
                Frame::response(frame.id, r).unwrap()
            }
            "initialize_runner.request.json" => {
                assert_eq!(kind, FrameKind::Request);
                let p = round_trip_typed::<InitializeRunnerParams>(
                    frame.params.as_ref().expect("params"),
                );
                Frame::request(frame.id, frame.method.unwrap(), Some(p)).unwrap()
            }
            "initialize_runner.response.json" | "initialize_runner_degraded.response.json" => {
                assert_eq!(kind, FrameKind::Response);
                let r = round_trip_typed::<InitializeRunnerResult>(
                    frame.result.as_ref().expect("result"),
                );
                Frame::response(frame.id, r).unwrap()
            }
            "fs_list.request.json" => {
                assert_eq!(kind, FrameKind::Request);
                let p = round_trip_typed::<FsListParams>(frame.params.as_ref().expect("params"));
                Frame::request(frame.id, frame.method.unwrap(), Some(p)).unwrap()
            }
            "fs_list.response.json" => {
                assert_eq!(kind, FrameKind::Response);
                let r = round_trip_typed::<FsListResult>(frame.result.as_ref().expect("result"));
                Frame::response(frame.id, r).unwrap()
            }
            "fs_read.request.json" => {
                assert_eq!(kind, FrameKind::Request);
                let p = round_trip_typed::<FsReadParams>(frame.params.as_ref().expect("params"));
                Frame::request(frame.id, frame.method.unwrap(), Some(p)).unwrap()
            }
            "fs_read.response.json" => {
                assert_eq!(kind, FrameKind::Response);
                let r = round_trip_typed::<FsReadResult>(frame.result.as_ref().expect("result"));
                Frame::response(frame.id, r).unwrap()
            }
            "fs_search.request.json" => {
                assert_eq!(kind, FrameKind::Request);
                let p = round_trip_typed::<FsSearchParams>(frame.params.as_ref().expect("params"));
                Frame::request(frame.id, frame.method.unwrap(), Some(p)).unwrap()
            }
            "fs_search.response.json" => {
                assert_eq!(kind, FrameKind::Response);
                let r = round_trip_typed::<FsSearchResult>(frame.result.as_ref().expect("result"));
                Frame::response(frame.id, r).unwrap()
            }
            "fs_patch.request.json" => {
                assert_eq!(kind, FrameKind::Request);
                let p = round_trip_typed::<FsPatchParams>(frame.params.as_ref().expect("params"));
                Frame::request(frame.id, frame.method.unwrap(), Some(p)).unwrap()
            }
            "fs_patch.response.json" => {
                assert_eq!(kind, FrameKind::Response);
                let r = round_trip_typed::<FsPatchResult>(frame.result.as_ref().expect("result"));
                Frame::response(frame.id, r).unwrap()
            }
            "exec_run.request.json" => {
                assert_eq!(kind, FrameKind::Request);
                let p = round_trip_typed::<ExecRunParams>(frame.params.as_ref().expect("params"));
                Frame::request(frame.id, frame.method.unwrap(), Some(p)).unwrap()
            }
            "exec_run.response.json" | "exec_run_signaled.response.json" => {
                assert_eq!(kind, FrameKind::Response);
                let r = round_trip_typed::<ExecRunResult>(frame.result.as_ref().expect("result"));
                Frame::response(frame.id, r).unwrap()
            }
            "exec_output_utf8.notification.json"
            | "exec_output_base64.notification.json"
            | "exec_run_timeout.notification.json" => {
                assert_eq!(kind, FrameKind::Notification);
                assert!(frame.id.is_absent(), "notification must have absent id");
                let p =
                    round_trip_typed::<ExecOutputParams>(frame.params.as_ref().expect("params"));
                Frame::notification(frame.method.unwrap(), Some(p)).unwrap()
            }
            "fs_patch_conflict.response.json" => {
                assert_eq!(kind, FrameKind::ErrorResponse);
                assert!(frame.error.is_some(), "expected error payload");
                frame
            }
            "exec_cancel.request.json" => {
                assert_eq!(kind, FrameKind::Request);
                assert_eq!(frame.id.as_str(), Some("req-cancel-1"));
                let p =
                    round_trip_typed::<ExecCancelParams>(frame.params.as_ref().expect("params"));
                Frame::request(frame.id, frame.method.unwrap(), Some(p)).unwrap()
            }
            "exec_cancel.response.json" => {
                assert_eq!(kind, FrameKind::Response);
                let r =
                    round_trip_typed::<ExecCancelResult>(frame.result.as_ref().expect("result"));
                Frame::response(frame.id, r).unwrap()
            }
            other => panic!("unhandled fixture {other}"),
        };

        let ndjson = encode_ndjson_line(&rebuilt).expect("encode_ndjson_line");
        assert!(ndjson.ends_with(b"\n"));
        let body = &ndjson[..ndjson.len() - 1];
        assert!(!body.contains(&b'\n') && !body.contains(&b'\r'));

        let roundtripped: Value = serde_json::from_slice(body).expect("re-parse encoded NDJSON");
        assert_eq!(roundtripped, original, "fixture {name} round-trip mismatch");
    }
}

#[test]
fn golden_errors_ndjson_round_trip() {
    let raw = fs::read_to_string(testdata_dir().join("errors.ndjson")).expect("read errors.ndjson");
    let lines: Vec<&str> = raw.lines().filter(|l| !l.trim().is_empty()).collect();
    assert_eq!(lines.len(), 19, "expected 19 lines in errors.ndjson");

    for (idx, line) in lines.iter().enumerate() {
        let original: Value = serde_json::from_str(line).expect("parse error JSON");
        let (frame, kind) = decode_frame_bytes(line.as_bytes()).expect("decode error frame");
        assert_eq!(kind, FrameKind::ErrorResponse);

        let err_obj = frame.error.as_ref().expect("error object");
        let expected_name = error_name_for_code(err_obj.code)
            .unwrap_or_else(|| panic!("unknown code {}", err_obj.code));
        assert_eq!(err_obj.error_name(), Some(expected_name));

        if idx < 2 {
            assert!(frame.id.is_null(), "line {} expected null id", idx + 1);
        } else {
            assert!(
                frame.id.as_i64().is_some(),
                "line {} expected i64 id",
                idx + 1
            );
        }

        let rebuilt = Frame::error_response(frame.id, frame.error.unwrap()).unwrap();
        let encoded = encode_ndjson_line(&rebuilt).unwrap();
        let reparsed: Value = serde_json::from_slice(&encoded[..encoded.len() - 1]).unwrap();
        assert_eq!(
            reparsed,
            original,
            "errors.ndjson line {} mismatch",
            idx + 1
        );
    }
}

#[test]
fn rpc_id_rejects_floats_and_preserves_i64() {
    let big = r#"{"jsonrpc":"2.0","id":9007199254740993,"method":"runner.ping","params":{}}"#;
    let (frame, kind) = decode_frame_bytes(big.as_bytes()).unwrap();
    assert_eq!(kind, FrameKind::Request);
    assert_eq!(frame.id.as_i64(), Some(9007199254740993));

    let float_id = r#"{"jsonrpc":"2.0","id":1.5,"method":"runner.ping","params":{}}"#;
    assert!(decode_frame_bytes(float_id.as_bytes()).is_err());
}

#[test]
fn ndjson_reader_enforces_max_frame_size() {
    let mut oversized = vec![b'a'; MAX_FRAME_BYTES + 16];
    oversized.push(b'\n');
    let mut cursor = Cursor::new(oversized);
    let err = read_ndjson_frame(&mut cursor).unwrap_err();
    assert_eq!(err, FrameError::TooLarge);
}

#[test]
fn initialize_fails_closed_when_sandbox_unavailable_unless_degraded_allowed() {
    let missing_probe = || SandboxProbe {
        capabilities: SandboxCapabilities {
            landlock_abi: 0,
            seccomp: true,
            net_namespace: false,
            git_read_only_protected: false,
        },
        degraded_reason: Some("landlock_create_ruleset returned ENOSYS".to_string()),
    };

    // Fail-closed when allowDegradedSandbox is false.
    let req = br#"{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"1.0","workspaceRoot":"/tmp","allowDegradedSandbox":false}}"#;
    let mut reader = Cursor::new([req.as_slice(), b"\n"].concat());
    let mut out = Vec::new();
    let mut server = RunnerServer::new(false);
    server
        .serve_with_probe(&mut reader, &mut out, missing_probe)
        .unwrap();
    let (resp, kind) = decode_frame_bytes(out.trim_ascii_end()).unwrap();
    assert_eq!(kind, FrameKind::ErrorResponse);
    let err = resp.error.unwrap();
    assert_eq!(err.code, CODE_SANDBOX_UNAVAILABLE);
    assert_eq!(err.error_name(), Some(ERR_NAME_SANDBOX_UNAVAILABLE));

    // Degraded mode succeeds when allowDegradedSandbox is true (or CLI flag is set).
    let req_degraded = br#"{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"1.0","workspaceRoot":"/tmp","allowDegradedSandbox":true}}"#;
    let mut reader2 = Cursor::new([req_degraded.as_slice(), b"\n"].concat());
    let mut out2 = Vec::new();
    let mut server2 = RunnerServer::new(false);
    server2
        .serve_with_probe(&mut reader2, &mut out2, missing_probe)
        .unwrap();
    let (resp2, kind2) = decode_frame_bytes(out2.trim_ascii_end()).unwrap();
    assert_eq!(kind2, FrameKind::Response);
    let res: InitializeRunnerResult = serde_json::from_value(resp2.result.unwrap()).unwrap();
    assert!(res.degraded_sandbox);
    assert_eq!(
        res.degraded_reason.as_deref(),
        Some("landlock_create_ruleset returned ENOSYS")
    );
    assert_eq!(res.capabilities.landlock_abi, 0);
    assert_eq!(server2.workspace_root(), Some(std::path::Path::new("/tmp")));
}

#[test]
fn invalid_json_syntax_vs_invalid_request_error_codes() {
    let malformed = br#"{not json"#;
    let err_parse = decode_frame_bytes(malformed).unwrap_err();
    assert_eq!(err_parse.to_rpc_error().code, CODE_PARSE_ERROR);
    assert_eq!(err_parse.response_id(), RpcId::Null);

    // Valid JSON missing `jsonrpc` must return -32600 INVALID_REQUEST and preserve valid `id`.
    let missing_jsonrpc = br#"{"id":42,"method":"runner.ping"}"#;
    let err_invalid = decode_frame_bytes(missing_jsonrpc).unwrap_err();
    assert_eq!(err_invalid.to_rpc_error().code, CODE_INVALID_REQUEST);
    assert_eq!(err_invalid.response_id(), RpcId::Int(42));

    // Oversized frame error must include maxBytes in error.data.
    let too_large_err = FrameError::TooLarge.to_rpc_error();
    assert_eq!(too_large_err.code, CODE_FRAME_TOO_LARGE);
    assert_eq!(
        too_large_err
            .data
            .as_ref()
            .and_then(|d| d.get("maxBytes"))
            .and_then(|v| v.as_u64()),
        Some(MAX_FRAME_BYTES as u64)
    );
}

#[test]
fn duplicate_initialize_and_relative_workspace_rejected() {
    let ok_probe = || SandboxProbe {
        capabilities: SandboxCapabilities {
            landlock_abi: 7,
            seccomp: true,
            net_namespace: false,
            git_read_only_protected: true,
        },
        degraded_reason: None,
    };

    let rel_req = br#"{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"1.0","workspaceRoot":"relative/path","allowDegradedSandbox":false}}"#;
    let mut reader = Cursor::new([rel_req.as_slice(), b"\n"].concat());
    let mut out = Vec::new();
    let mut server = RunnerServer::new(false);
    server
        .serve_with_probe(&mut reader, &mut out, ok_probe)
        .unwrap();
    let (resp, kind) = decode_frame_bytes(out.trim_ascii_end()).unwrap();
    assert_eq!(kind, FrameKind::ErrorResponse);
    assert_eq!(resp.error.unwrap().code, CODE_INVALID_PARAMS);

    // First valid initialize succeeds; second initialize fails with -32600 INVALID_REQUEST.
    let two_reqs = concat!(
        r#"{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"1.0","workspaceRoot":"/tmp","allowDegradedSandbox":false}}"#,
        "\n",
        r#"{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"1.0","workspaceRoot":"/tmp","allowDegradedSandbox":false}}"#,
        "\n"
    );
    let mut reader2 = Cursor::new(two_reqs.as_bytes());
    let mut out2 = Vec::new();
    let mut server2 = RunnerServer::new(false);
    server2
        .serve_with_probe(&mut reader2, &mut out2, ok_probe)
        .unwrap();
    let lines: Vec<&str> = std::str::from_utf8(&out2).unwrap().lines().collect();
    assert_eq!(lines.len(), 2);
    let (_, k1) = decode_frame_bytes(lines[0].as_bytes()).unwrap();
    let (f2, k2) = decode_frame_bytes(lines[1].as_bytes()).unwrap();
    assert_eq!(k1, FrameKind::Response);
    assert_eq!(k2, FrameKind::ErrorResponse);
    assert_eq!(f2.error.unwrap().code, CODE_INVALID_REQUEST);
}

#[test]
fn client_lifecycle_notifications_round_trip() {
    #[derive(serde::Deserialize, Serialize)]
    #[serde(rename_all = "camelCase", deny_unknown_fields)]
    struct Event {
        session_id: String,
        seq: u64,
        ts_unix_ms: u64,
        #[serde(skip_serializing_if = "Option::is_none")]
        turn_id: Option<String>,
        #[serde(rename = "type")]
        kind: String,
        payload: serde_json::Map<String, Value>,
    }
    let raw = fs::read_to_string(testdata_dir().join("client/lifecycle.ndjson")).unwrap();
    let mut types = std::collections::BTreeSet::new();
    for line in raw.lines() {
        let (frame, kind) = decode_frame_bytes(line.as_bytes()).unwrap();
        assert_eq!(kind, FrameKind::Notification);
        assert_eq!(frame.method.as_deref(), Some("event.emitted"));
        let event: Event = serde_json::from_value(frame.params.unwrap()).unwrap();
        assert!(types.insert(event.kind.clone()));
        assert!(!event.payload.is_empty() && event.seq > 0);
        let rebuilt =
            Frame::notification("event.emitted", Some(serde_json::to_value(event).unwrap()))
                .unwrap();
        assert_eq!(
            serde_json::to_value(rebuilt).unwrap(),
            serde_json::from_str::<Value>(line).unwrap()
        );
    }
    assert_eq!(types.len(), 9);
}
