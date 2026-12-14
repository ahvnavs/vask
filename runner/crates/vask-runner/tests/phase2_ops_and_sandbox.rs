use std::fs;
use std::io::{BufReader, BufWriter, Cursor, Write};
use std::os::unix::fs::symlink;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::thread;
use vask_runner::crypto::sha256_hex;
use vask_runner::ipc::*;
use vask_runner::server::RunnerServer;

static TEST_SEQ: AtomicU64 = AtomicU64::new(1);

struct TempWorkspace {
    base: PathBuf,
    ws: PathBuf,
    outside: PathBuf,
}

impl TempWorkspace {
    fn new(name: &str) -> Self {
        let seq = TEST_SEQ.fetch_add(1, Ordering::Relaxed);
        let base =
            std::env::temp_dir().join(format!("vask-p2-rust-{name}-{}-{seq}", std::process::id()));
        let ws = base.join("ws");
        let outside = base.join("outside");
        fs::create_dir_all(&ws).unwrap();
        fs::create_dir_all(&outside).unwrap();
        Self { base, ws, outside }
    }
}

impl Drop for TempWorkspace {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.base);
    }
}

fn run_session(frames: Vec<Frame>) -> Vec<Frame> {
    let mut input = Vec::new();
    for f in &frames {
        input.extend_from_slice(&encode_ndjson_line(f).unwrap());
    }
    let mut reader = Cursor::new(input);
    let mut output = Vec::new();
    let mut server = RunnerServer::new(false);
    server.serve(&mut reader, &mut output).unwrap();

    std::str::from_utf8(&output)
        .unwrap()
        .lines()
        .filter(|l| !l.trim().is_empty())
        .map(|l| decode_frame_bytes(l.as_bytes()).unwrap().0)
        .collect()
}

fn init_frame(id: i64, ws: &Path) -> Frame {
    Frame::request(
        RpcId::Int(id),
        "initialize",
        Some(
            serde_json::to_value(InitializeRunnerParams {
                protocol_version: PROTOCOL_VERSION.to_string(),
                workspace_root: ws.to_string_lossy().into_owned(),
                allow_degraded_sandbox: false,
            })
            .unwrap(),
        ),
    )
    .unwrap()
}

#[test]
fn fs_read_search_patch_and_rollback_atomicity() {
    let tw = TempWorkspace::new("fs-ops");
    fs::create_dir_all(tw.ws.join("src")).unwrap();
    let initial = "line1\nhello world\nline3\n";
    fs::write(tw.ws.join("src/app.txt"), initial).unwrap();
    fs::write(tw.ws.join("src/old.txt"), "legacy\n").unwrap();
    fs::write(tw.ws.join("src/del.txt"), "delete me\n").unwrap();

    let sha_app = sha256_hex(initial.as_bytes());
    let sha_old = sha256_hex(b"legacy\n");
    let sha_del = sha256_hex(b"delete me\n");

    let reqs = vec![
        init_frame(1, &tw.ws),
        Frame::request(
            RpcId::Int(2),
            "fs.read",
            Some(
                serde_json::to_value(FsReadParams {
                    path: "src/app.txt".to_string(),
                    start_line: Some(2),
                    end_line: Some(2),
                    max_bytes: Some(4096),
                })
                .unwrap(),
            ),
        )
        .unwrap(),
        Frame::request(
            RpcId::Int(3),
            "fs.search",
            Some(
                serde_json::to_value(FsSearchParams {
                    query: r"hello\s+\w+".to_string(),
                    mode: SearchMode::Regex,
                    glob: Some("*.txt".to_string()),
                    case_sensitive: true,
                    max_results: 20,
                    include_hidden: false,
                })
                .unwrap(),
            ),
        )
        .unwrap(),
        // Patch with bad sha on 2nd op must roll back 1st op completely.
        Frame::request(
            RpcId::Int(4),
            "fs.patch",
            Some(
                serde_json::to_value(FsPatchParams {
                    call_id: "call_rollback".to_string(),
                    dry_run: false,
                    operations: vec![
                        FsPatchOperation::Create {
                            path: "src/created_then_rolled_back.txt".to_string(),
                            content: "should not persist\n".to_string(),
                            expected_sha256: None,
                        },
                        FsPatchOperation::Delete {
                            path: "src/del.txt".to_string(),
                            expected_sha256: Some("0".repeat(64)),
                        },
                    ],
                })
                .unwrap(),
            ),
        )
        .unwrap(),
    ];

    let resps = run_session(reqs);
    assert_eq!(resps.len(), 4);

    let read_res: FsReadResult = serde_json::from_value(resps[1].result.clone().unwrap()).unwrap();
    assert_eq!(read_res.content, "hello world\n");
    assert_eq!(read_res.total_lines, 3);
    assert_eq!(read_res.sha256, sha256_hex(initial.as_bytes()));

    let search_res: FsSearchResult =
        serde_json::from_value(resps[2].result.clone().unwrap()).unwrap();
    assert_eq!(search_res.matches.len(), 1);
    assert_eq!(search_res.matches[0].path, "src/app.txt");
    assert_eq!(search_res.matches[0].line, 2);
    assert_eq!(search_res.matches[0].column, 1);

    let err_rollback = resps[3].error.as_ref().expect("expected patch conflict");
    assert_eq!(err_rollback.code, CODE_PATCH_CONFLICT);
    assert!(!tw.ws.join("src/created_then_rolled_back.txt").exists());
    assert!(tw.ws.join("src/del.txt").exists());

    // Valid 4-op atomic patch (replace, create, rename, delete) in next session.
    let resps2 = run_session(vec![
        init_frame(1, &tw.ws),
        Frame::request(
            RpcId::Int(5),
            "fs.patch",
            Some(
                serde_json::to_value(FsPatchParams {
                    call_id: "call_valid".to_string(),
                    dry_run: false,
                    operations: vec![
                        FsPatchOperation::Replace {
                            path: "src/app.txt".to_string(),
                            expected_sha256: Some(sha_app),
                            hunks: vec![FsPatchHunk {
                                old_start: 2,
                                old_lines: 1,
                                old_text: "hello world".to_string(),
                                new_text: "hello vask".to_string(),
                            }],
                        },
                        FsPatchOperation::Create {
                            path: "src/new_dir/created.txt".to_string(),
                            content: "brand new\n".to_string(),
                            expected_sha256: None,
                        },
                        FsPatchOperation::Rename {
                            path: "src/old.txt".to_string(),
                            new_path: "src/renamed.txt".to_string(),
                            expected_sha256: Some(sha_old),
                        },
                        FsPatchOperation::Delete {
                            path: "src/del.txt".to_string(),
                            expected_sha256: Some(sha_del),
                        },
                    ],
                })
                .unwrap(),
            ),
        )
        .unwrap(),
    ]);
    assert_eq!(resps2.len(), 2);

    let patch_res: FsPatchResult =
        serde_json::from_value(resps2[1].result.clone().unwrap()).unwrap();
    assert!(patch_res.applied);
    assert_eq!(patch_res.files.len(), 4);
    assert_eq!(
        fs::read_to_string(tw.ws.join("src/app.txt")).unwrap(),
        "line1\nhello vask\nline3\n"
    );
    assert_eq!(
        fs::read_to_string(tw.ws.join("src/new_dir/created.txt")).unwrap(),
        "brand new\n"
    );
    assert!(!tw.ws.join("src/old.txt").exists());
    assert_eq!(
        fs::read_to_string(tw.ws.join("src/renamed.txt")).unwrap(),
        "legacy\n"
    );
    assert!(!tw.ws.join("src/del.txt").exists());
}

#[test]
fn path_traversal_symlink_escape_and_git_write_blocked() {
    let tw = TempWorkspace::new("path-escape");
    fs::write(tw.outside.join("secret.txt"), "TOP_SECRET_NEEDLE\n").unwrap();
    fs::create_dir_all(tw.ws.join(".git")).unwrap();
    fs::write(tw.ws.join(".git/config"), "[core]\n\tbare = false\n").unwrap();
    fs::write(tw.ws.join("inside.txt"), "safe content\n").unwrap();

    // Symlink inside workspace pointing outside workspaceRoot.
    symlink(tw.outside.join("secret.txt"), tw.ws.join("escape_link.txt")).unwrap();
    // Symlink inside workspace pointing to .git/config.
    symlink(tw.ws.join(".git/config"), tw.ws.join("git_link.txt")).unwrap();

    let reqs = vec![
        init_frame(1, &tw.ws),
        // 1: ../ traversal on fs.read
        Frame::request(
            RpcId::Int(2),
            "fs.read",
            Some(
                serde_json::to_value(FsReadParams {
                    path: "../outside/secret.txt".to_string(),
                    start_line: None,
                    end_line: None,
                    max_bytes: None,
                })
                .unwrap(),
            ),
        )
        .unwrap(),
        // 2: symlink escape on fs.read
        Frame::request(
            RpcId::Int(3),
            "fs.read",
            Some(
                serde_json::to_value(FsReadParams {
                    path: "escape_link.txt".to_string(),
                    start_line: None,
                    end_line: None,
                    max_bytes: None,
                })
                .unwrap(),
            ),
        )
        .unwrap(),
        // 3: fs.search must skip .git/ and ignore escape_link.txt
        Frame::request(
            RpcId::Int(4),
            "fs.search",
            Some(
                serde_json::to_value(FsSearchParams {
                    query: "TOP_SECRET_NEEDLE".to_string(),
                    mode: SearchMode::Literal,
                    glob: None,
                    case_sensitive: true,
                    max_results: 20,
                    include_hidden: true,
                })
                .unwrap(),
            ),
        )
        .unwrap(),
        // 4: fs.search must also skip .git/config even with includeHidden: true
        Frame::request(
            RpcId::Int(5),
            "fs.search",
            Some(
                serde_json::to_value(FsSearchParams {
                    query: "bare = false".to_string(),
                    mode: SearchMode::Literal,
                    glob: None,
                    case_sensitive: true,
                    max_results: 20,
                    include_hidden: true,
                })
                .unwrap(),
            ),
        )
        .unwrap(),
        // 5: fs.patch direct .git/config mutation blocked
        Frame::request(
            RpcId::Int(6),
            "fs.patch",
            Some(
                serde_json::to_value(FsPatchParams {
                    call_id: "c_git".to_string(),
                    dry_run: false,
                    operations: vec![FsPatchOperation::Replace {
                        path: ".git/config".to_string(),
                        expected_sha256: None,
                        hunks: vec![FsPatchHunk {
                            old_start: 1,
                            old_lines: 1,
                            old_text: "[core]".to_string(),
                            new_text: "[core]\n\tpwn = true".to_string(),
                        }],
                    }],
                })
                .unwrap(),
            ),
        )
        .unwrap(),
        // 6: fs.patch symlink-to-.git mutation blocked
        Frame::request(
            RpcId::Int(7),
            "fs.patch",
            Some(
                serde_json::to_value(FsPatchParams {
                    call_id: "c_git_link".to_string(),
                    dry_run: false,
                    operations: vec![FsPatchOperation::Delete {
                        path: "git_link.txt".to_string(),
                        expected_sha256: None,
                    }],
                })
                .unwrap(),
            ),
        )
        .unwrap(),
        // 7: fs.patch symlink escape create/replace blocked
        Frame::request(
            RpcId::Int(8),
            "fs.patch",
            Some(
                serde_json::to_value(FsPatchParams {
                    call_id: "c_escape_patch".to_string(),
                    dry_run: false,
                    operations: vec![FsPatchOperation::Delete {
                        path: "escape_link.txt".to_string(),
                        expected_sha256: None,
                    }],
                })
                .unwrap(),
            ),
        )
        .unwrap(),
    ];

    let resps = run_session(reqs);
    assert_eq!(resps.len(), 8);

    assert_eq!(
        resps[1].error.as_ref().unwrap().code,
        CODE_SANDBOX_PATH_DENIED
    );
    assert_eq!(
        resps[2].error.as_ref().unwrap().code,
        CODE_SANDBOX_PATH_DENIED
    );

    let search_secret: FsSearchResult =
        serde_json::from_value(resps[3].result.clone().unwrap()).unwrap();
    assert!(
        search_secret.matches.is_empty(),
        "external symlink leaked into fs.search: {:?}",
        search_secret.matches
    );

    let search_git: FsSearchResult =
        serde_json::from_value(resps[4].result.clone().unwrap()).unwrap();
    assert!(
        search_git.matches.is_empty(),
        ".git leaked into fs.search: {:?}",
        search_git.matches
    );

    assert_eq!(
        resps[5].error.as_ref().unwrap().code,
        CODE_SANDBOX_PATH_DENIED
    );
    assert_eq!(
        resps[6].error.as_ref().unwrap().code,
        CODE_SANDBOX_PATH_DENIED
    );
    assert_eq!(
        resps[7].error.as_ref().unwrap().code,
        CODE_SANDBOX_PATH_DENIED
    );

    // Ensure .git/config and outside/secret.txt are untouched.
    assert_eq!(
        fs::read_to_string(tw.ws.join(".git/config")).unwrap(),
        "[core]\n\tbare = false\n"
    );
    assert_eq!(
        fs::read_to_string(tw.outside.join("secret.txt")).unwrap(),
        "TOP_SECRET_NEEDLE\n"
    );
}

#[test]
fn exec_run_landlock_seccomp_env_and_binary_output() {
    let tw = TempWorkspace::new("exec");
    let escape_target = tw.outside.join("landlock_escape.txt");

    let reqs = vec![
        init_frame(1, &tw.ws),
        // 1: Attempt outside-workspace write -> Landlock EACCES
        Frame::request(
            RpcId::Int(2),
            "exec.run",
            Some(
                serde_json::to_value(ExecRunParams {
                    call_id: "c_escape_write".to_string(),
                    argv: vec![
                        "sh".to_string(),
                        "-c".to_string(),
                        format!("echo pwn > {}", escape_target.display()),
                    ],
                    cwd: ".".to_string(),
                    sandbox_profile: SandboxProfile::WorkspaceWrite,
                    network_mode: NetworkMode::Deny,
                    allow_git_write: false,
                    env: Default::default(),
                    timeout_ms: 5000,
                    max_output_bytes: 65536,
                })
                .unwrap(),
            ),
        )
        .unwrap(),
        // 2: Attempt AF_INET socket -> seccomp EPERM (not SIGSYS)
        Frame::request(
            RpcId::Int(3),
            "exec.run",
            Some(
                serde_json::to_value(ExecRunParams {
                    call_id: "c_net_deny".to_string(),
                    argv: vec![
                        "python3".to_string(),
                        "-c".to_string(),
                        "import socket, errno\ntry:\n socket.socket(socket.AF_INET, socket.SOCK_STREAM)\nexcept OSError as e:\n print('ERRNO', e.errno)\n raise SystemExit(42 if e.errno == errno.EPERM else 99)".to_string(),
                    ],
                    cwd: ".".to_string(),
                    sandbox_profile: SandboxProfile::WorkspaceWrite,
                    network_mode: NetworkMode::Deny,
                    allow_git_write: false,
                    env: Default::default(),
                    timeout_ms: 5000,
                    max_output_bytes: 65536,
                })
                .unwrap(),
            ),
        )
        .unwrap(),
        // 3: Binary stdout -> base64 exec.output
        Frame::request(
            RpcId::Int(4),
            "exec.run",
            Some(
                serde_json::to_value(ExecRunParams {
                    call_id: "c_binary".to_string(),
                    argv: vec![
                        "sh".to_string(),
                        "-c".to_string(),
                        r"printf '\377\376\000hello'".to_string(),
                    ],
                    cwd: ".".to_string(),
                    sandbox_profile: SandboxProfile::ReadOnly,
                    network_mode: NetworkMode::Deny,
                    allow_git_write: false,
                    env: Default::default(),
                    timeout_ms: 5000,
                    max_output_bytes: 65536,
                })
                .unwrap(),
            ),
        )
        .unwrap(),
    ];

    // Use a real OS pipe so stdin stays open while async exec.run calls complete.
    let (in_rd, mut in_wr) = std::io::pipe().unwrap();
    let (out_rd, out_wr) = std::io::pipe().unwrap();

    let server_thread = thread::spawn(move || {
        let mut server = RunnerServer::new(false);
        server
            .serve(BufReader::new(in_rd), BufWriter::new(out_wr))
            .unwrap();
    });

    for f in &reqs {
        in_wr.write_all(&encode_ndjson_line(f).unwrap()).unwrap();
    }
    in_wr.flush().unwrap();

    let mut reader = BufReader::new(out_rd);
    let mut frames = Vec::new();
    let mut resp_count = 0usize;
    while resp_count < reqs.len() {
        let (frame, kind) = read_ndjson_frame(&mut reader)
            .unwrap()
            .expect("unexpected EOF from server");
        if matches!(kind, FrameKind::Response | FrameKind::ErrorResponse) {
            resp_count += 1;
        }
        frames.push(frame);
    }
    drop(in_wr);
    server_thread.join().unwrap();

    let find_resp = |id: i64| -> ExecRunResult {
        let f = frames
            .iter()
            .find(|fr| fr.id == RpcId::Int(id))
            .expect("response frame");
        serde_json::from_value(f.result.clone().unwrap()).unwrap()
    };

    let r_escape = find_resp(2);
    assert_ne!(r_escape.exit_code, Some(0));
    assert!(
        !escape_target.exists(),
        "Landlock failed to block external write"
    );

    let r_net = find_resp(3);
    assert_eq!(
        r_net.exit_code,
        Some(42),
        "expected python3 AF_INET socket to fail with EPERM (exit 42), got {r_net:?}"
    );
    assert!(
        r_net.signal.is_none(),
        "seccomp should return EPERM, not SIGSYS"
    );

    let r_bin = find_resp(4);
    assert_eq!(r_bin.exit_code, Some(0));
    let bin_notifs: Vec<ExecOutputParams> = frames
        .iter()
        .filter(|f| f.method.as_deref() == Some("exec.output"))
        .filter_map(|f| serde_json::from_value::<ExecOutputParams>(f.params.clone()?).ok())
        .filter(|p| p.call_id == "c_binary")
        .collect();
    assert_eq!(bin_notifs.len(), 1);
    assert_eq!(bin_notifs[0].encoding, ExecEncoding::Base64);
    assert_eq!(bin_notifs[0].data, "//4AaGVsbG8=");
}

#[test]
fn grandchild_holding_stdout_is_killed_on_timeout_and_deep_regex_rejected() {
    let tw = TempWorkspace::new("grandchild-regex");
    fs::write(tw.ws.join("a.txt"), "hello\n").unwrap();

    // Leader exits immediately while background grandchild holds stdout open; timeout must kill -pgid.
    let deep_regex = format!("{}a{}", "(".repeat(120), ")".repeat(120));
    let reqs = vec![
        init_frame(1, &tw.ws),
        Frame::request(
            RpcId::Int(2),
            "fs.search",
            Some(
                serde_json::to_value(FsSearchParams {
                    query: deep_regex,
                    mode: SearchMode::Regex,
                    glob: Some("**/**/**/**/*.txt".to_string()),
                    case_sensitive: true,
                    max_results: 10,
                    include_hidden: false,
                })
                .unwrap(),
            ),
        )
        .unwrap(),
        Frame::request(
            RpcId::Int(3),
            "exec.run",
            Some(
                serde_json::to_value(ExecRunParams {
                    call_id: "c_grandchild_timeout".to_string(),
                    argv: vec!["sh".to_string(), "-c".to_string(), "sleep 30 &".to_string()],
                    cwd: ".".to_string(),
                    sandbox_profile: SandboxProfile::ReadOnly,
                    network_mode: NetworkMode::Deny,
                    allow_git_write: false,
                    env: Default::default(),
                    timeout_ms: 150,
                    max_output_bytes: 65536,
                })
                .unwrap(),
            ),
        )
        .unwrap(),
    ];

    let (in_rd, mut in_wr) = std::io::pipe().unwrap();
    let (out_rd, out_wr) = std::io::pipe().unwrap();

    let server_thread = thread::spawn(move || {
        let mut server = RunnerServer::new(false);
        server
            .serve(BufReader::new(in_rd), BufWriter::new(out_wr))
            .unwrap();
    });

    for f in &reqs {
        in_wr.write_all(&encode_ndjson_line(f).unwrap()).unwrap();
    }
    in_wr.flush().unwrap();

    let mut reader = BufReader::new(out_rd);
    let mut frames = Vec::new();
    let mut resp_count = 0usize;
    while resp_count < reqs.len() {
        let (frame, kind) = read_ndjson_frame(&mut reader)
            .unwrap()
            .expect("unexpected EOF from server");
        if matches!(kind, FrameKind::Response | FrameKind::ErrorResponse) {
            resp_count += 1;
        }
        frames.push(frame);
    }
    drop(in_wr);
    server_thread.join().unwrap();

    let regex_err = frames
        .iter()
        .find(|f| f.id == RpcId::Int(2))
        .unwrap()
        .error
        .as_ref()
        .expect("deeply nested regex must fail gracefully");
    assert_eq!(regex_err.code, CODE_INVALID_PARAMS);

    let exec_res: ExecRunResult = serde_json::from_value(
        frames
            .iter()
            .find(|f| f.id == RpcId::Int(3))
            .unwrap()
            .result
            .clone()
            .unwrap(),
    )
    .unwrap();
    assert!(
        exec_res.timed_out,
        "expected timed_out=true when grandchild kept stdout open: {exec_res:?}"
    );
}

#[test]
fn health_flag_reports_all_sandbox_capabilities() {
    let bin = env!("CARGO_BIN_EXE_vask-runner");
    let out = std::process::Command::new(bin)
        .arg("--health")
        .output()
        .expect("run vask-runner --health");
    assert!(
        out.status.success(),
        "vask-runner --health exited with {:?}: {}",
        out.status,
        String::from_utf8_lossy(&out.stderr)
    );
    let stdout = String::from_utf8_lossy(&out.stdout);
    for token in [
        "ok vask-runner=",
        "ipc=1.0",
        "landlockAbi=",
        "seccomp=",
        "gitReadOnlyProtected=",
        "netNamespace=",
    ] {
        assert!(
            stdout.contains(token),
            "expected {token:?} in --health output, got: {stdout:?}"
        );
    }
    let fields: std::collections::HashMap<&str, &str> = stdout
        .split_whitespace()
        .filter_map(|tok| tok.split_once('='))
        .collect();
    assert!(
        fields
            .get("landlockAbi")
            .and_then(|v| v.parse::<i32>().ok())
            .is_some(),
        "landlockAbi must parse as integer: {stdout:?}"
    );
    for bool_key in ["seccomp", "gitReadOnlyProtected", "netNamespace"] {
        assert!(
            matches!(fields.get(bool_key).copied(), Some("true" | "false")),
            "{bool_key} must be true or false: {stdout:?}"
        );
    }
}

#[test]
fn fs_list_containment_symlink_escape_git_omission_and_depth_bounds() {
    let tw = TempWorkspace::new("fs-list");
    fs::create_dir_all(tw.ws.join(".git/hooks")).unwrap();
    fs::write(tw.ws.join(".git/config"), "[core]\n").unwrap();
    fs::write(tw.ws.join(".git/hooks/pre-commit"), "#!/bin/sh\n").unwrap();

    fs::create_dir_all(tw.ws.join("a/b/c/d/e")).unwrap();
    fs::write(tw.ws.join("top.txt"), "top\n").unwrap();
    fs::write(tw.ws.join("a/l2.txt"), "l2\n").unwrap();
    fs::write(tw.ws.join("a/b/l3.txt"), "l3\n").unwrap();
    fs::write(tw.ws.join("a/b/c/l4.txt"), "l4\n").unwrap();
    fs::write(tw.ws.join("a/b/c/d/l5.txt"), "l5\n").unwrap();

    // Symlink pointing outside workspaceRoot must never be followed.
    fs::write(tw.outside.join("secret.txt"), "secret\n").unwrap();
    symlink(&tw.outside, tw.ws.join("escape_dir")).unwrap();
    symlink(tw.outside.join("secret.txt"), tw.ws.join("escape_file.txt")).unwrap();

    let resps = run_session(vec![
        init_frame(1, &tw.ws),
        // 1: default depth (2) on "."
        Frame::request(
            RpcId::Int(2),
            "fs.list",
            Some(
                serde_json::to_value(FsListParams {
                    respect_vaskignore: None,
                    path: ".".to_string(),
                    depth: None,
                    max_entries: None,
                })
                .unwrap(),
            ),
        )
        .unwrap(),
        // 2: excessive depth (10) clamped to max 4
        Frame::request(
            RpcId::Int(3),
            "fs.list",
            Some(
                serde_json::to_value(FsListParams {
                    respect_vaskignore: None,
                    path: ".".to_string(),
                    depth: Some(10),
                    max_entries: None,
                })
                .unwrap(),
            ),
        )
        .unwrap(),
        // 3: maxEntries truncation
        Frame::request(
            RpcId::Int(4),
            "fs.list",
            Some(
                serde_json::to_value(FsListParams {
                    respect_vaskignore: None,
                    path: ".".to_string(),
                    depth: Some(2),
                    max_entries: Some(1),
                })
                .unwrap(),
            ),
        )
        .unwrap(),
        // 4: path traversal rejected
        Frame::request(
            RpcId::Int(5),
            "fs.list",
            Some(
                serde_json::to_value(FsListParams {
                    respect_vaskignore: None,
                    path: "../outside".to_string(),
                    depth: None,
                    max_entries: None,
                })
                .unwrap(),
            ),
        )
        .unwrap(),
        // 5: symlink outside workspaceRoot rejected when targeted directly
        Frame::request(
            RpcId::Int(6),
            "fs.list",
            Some(
                serde_json::to_value(FsListParams {
                    respect_vaskignore: None,
                    path: "escape_dir".to_string(),
                    depth: None,
                    max_entries: None,
                })
                .unwrap(),
            ),
        )
        .unwrap(),
        // 6: regular file target returns INVALID_PARAMS
        Frame::request(
            RpcId::Int(7),
            "fs.list",
            Some(
                serde_json::to_value(FsListParams {
                    respect_vaskignore: None,
                    path: "top.txt".to_string(),
                    depth: None,
                    max_entries: None,
                })
                .unwrap(),
            ),
        )
        .unwrap(),
    ]);
    assert_eq!(resps.len(), 7);

    let default_list: FsListResult =
        serde_json::from_value(resps[1].result.clone().unwrap()).unwrap();
    let default_paths: Vec<&str> = default_list
        .entries
        .iter()
        .map(|e| e.path.as_str())
        .collect();
    assert!(!default_list.truncated);
    assert!(default_paths.contains(&"top.txt"));
    assert!(default_paths.contains(&"a"));
    assert!(default_paths.contains(&"a/l2.txt"));
    assert!(!default_paths.contains(&"a/b/l3.txt"));
    assert!(
        !default_paths
            .iter()
            .any(|p| p.contains(".git") || p.contains("escape") || p.contains("secret")),
        ".git and escaping symlinks must be omitted: {default_paths:?}"
    );

    let max_depth_list: FsListResult =
        serde_json::from_value(resps[2].result.clone().unwrap()).unwrap();
    let max_depth_paths: Vec<&str> = max_depth_list
        .entries
        .iter()
        .map(|e| e.path.as_str())
        .collect();
    assert!(max_depth_paths.contains(&"a/b/c/l4.txt"));
    assert!(
        !max_depth_paths.contains(&"a/b/c/d/l5.txt"),
        "depth must be capped at 4: {max_depth_paths:?}"
    );

    let trunc_list: FsListResult =
        serde_json::from_value(resps[3].result.clone().unwrap()).unwrap();
    assert!(trunc_list.truncated);
    assert_eq!(trunc_list.entries.len(), 1);

    assert_eq!(
        resps[4].error.as_ref().unwrap().code,
        CODE_SANDBOX_PATH_DENIED
    );
    assert_eq!(
        resps[5].error.as_ref().unwrap().code,
        CODE_SANDBOX_PATH_DENIED
    );
    assert_eq!(resps[6].error.as_ref().unwrap().code, CODE_INVALID_PARAMS);

    // Additional edge cases: dangling symlinks, symlink loops, .git direct/symlink, depth=0/maxEntries=0, exact maxEntries.
    let tw_edge = TempWorkspace::new("fs-list-edge");
    fs::create_dir_all(tw_edge.ws.join(".git/hooks")).unwrap();
    fs::write(tw_edge.ws.join(".git/config"), "[core]\n").unwrap();
    fs::create_dir_all(tw_edge.ws.join("sub")).unwrap();
    fs::write(tw_edge.ws.join("sub/only.txt"), "ok\n").unwrap();
    // Dangling symlink and internal symlink loop.
    symlink(
        tw_edge.ws.join("does_not_exist"),
        tw_edge.ws.join("dangling_link"),
    )
    .unwrap();
    symlink(tw_edge.ws.join(".."), tw_edge.ws.join("sub/escape_parent")).unwrap();
    symlink(tw_edge.ws.join("sub"), tw_edge.ws.join("sub/loop_self")).unwrap();
    symlink(tw_edge.ws.join(".git"), tw_edge.ws.join("git_dir_link")).unwrap();
    symlink(tw_edge.ws.join("."), tw_edge.ws.join("root_link")).unwrap();

    let edge_resps = run_session(vec![
        init_frame(1, &tw_edge.ws),
        // 1: exact maxEntries == 2 (sub + root_link), dangling & git links ignored -> truncated must be false
        Frame::request(
            RpcId::Int(2),
            "fs.list",
            Some(serde_json::json!({"depth": 1, "maxEntries": 2})),
        )
        .unwrap(),
        // 2: direct dangling symlink -> CODE_SANDBOX_PATH_DENIED
        Frame::request(
            RpcId::Int(3),
            "fs.list",
            Some(serde_json::json!({"path": "dangling_link"})),
        )
        .unwrap(),
        // 3: direct .git and symlink to .git -> empty entries
        Frame::request(
            RpcId::Int(4),
            "fs.list",
            Some(serde_json::json!({"path": ".git"})),
        )
        .unwrap(),
        Frame::request(
            RpcId::Int(5),
            "fs.list",
            Some(serde_json::json!({"path": "git_dir_link"})),
        )
        .unwrap(),
        // 4: depth=0 and maxEntries=0 -> CODE_INVALID_PARAMS
        Frame::request(
            RpcId::Int(6),
            "fs.list",
            Some(serde_json::json!({"path": ".", "depth": 0})),
        )
        .unwrap(),
        Frame::request(
            RpcId::Int(7),
            "fs.list",
            Some(serde_json::json!({"path": ".", "maxEntries": 0})),
        )
        .unwrap(),
        // 5: symlink to "." on fs.read returns INVALID_PARAMS (not a regular file), not path not found
        Frame::request(
            RpcId::Int(8),
            "fs.read",
            Some(serde_json::json!({"path": "root_link"})),
        )
        .unwrap(),
    ]);
    assert_eq!(edge_resps.len(), 8);

    let exact_list: FsListResult =
        serde_json::from_value(edge_resps[1].result.clone().unwrap()).unwrap();
    assert!(
        !exact_list.truncated,
        "exact maxEntries with dangling/git skipped must not be truncated: {exact_list:?}"
    );
    assert_eq!(exact_list.path, ".");
    assert_eq!(exact_list.entries.len(), 2);

    assert_eq!(
        edge_resps[2].error.as_ref().unwrap().code,
        CODE_SANDBOX_PATH_DENIED
    );

    let git_direct: FsListResult =
        serde_json::from_value(edge_resps[3].result.clone().unwrap()).unwrap();
    assert!(git_direct.entries.is_empty());
    let git_sym: FsListResult =
        serde_json::from_value(edge_resps[4].result.clone().unwrap()).unwrap();
    assert!(git_sym.entries.is_empty());

    assert_eq!(
        edge_resps[5].error.as_ref().unwrap().code,
        CODE_INVALID_PARAMS
    );
    assert_eq!(
        edge_resps[6].error.as_ref().unwrap().code,
        CODE_INVALID_PARAMS
    );
    let root_link_read_err = edge_resps[7].error.as_ref().unwrap();
    assert_eq!(root_link_read_err.code, CODE_INVALID_PARAMS);
    assert!(
        root_link_read_err.message.contains("not a regular file"),
        "expected not a regular file, got: {}",
        root_link_read_err.message
    );
}

#[test]
fn nested_git_patch_and_exec_cwd_inside_git_are_denied() {
    let tw = TempWorkspace::new("nested-git");
    fs::create_dir_all(tw.ws.join(".git/hooks")).unwrap();
    fs::create_dir_all(tw.ws.join("vendor/sub/.git/hooks")).unwrap();
    fs::write(tw.ws.join("vendor/sub/.git/config"), "[core]\n").unwrap();

    let resps = run_session(vec![
        init_frame(1, &tw.ws),
        // 1: nested .git fs.patch blocked
        Frame::request(
            RpcId::Int(2),
            "fs.patch",
            Some(
                serde_json::to_value(FsPatchParams {
                    call_id: "c_nested_git_patch".to_string(),
                    dry_run: false,
                    operations: vec![FsPatchOperation::Create {
                        path: "vendor/sub/.git/hooks/post-checkout".to_string(),
                        content: "pwn\n".to_string(),
                        expected_sha256: None,
                    }],
                })
                .unwrap(),
            ),
        )
        .unwrap(),
        // 2: exec.run cwd inside .git blocked when allowGitWrite is false
        Frame::request(
            RpcId::Int(3),
            "exec.run",
            Some(
                serde_json::to_value(ExecRunParams {
                    call_id: "c_git_cwd".to_string(),
                    argv: vec!["pwd".to_string()],
                    cwd: ".git".to_string(),
                    sandbox_profile: SandboxProfile::WorkspaceWrite,
                    network_mode: NetworkMode::Deny,
                    allow_git_write: false,
                    env: Default::default(),
                    timeout_ms: 5000,
                    max_output_bytes: 65536,
                })
                .unwrap(),
            ),
        )
        .unwrap(),
        // 3: exec.run cwd inside nested .git blocked when allowGitWrite is false
        Frame::request(
            RpcId::Int(4),
            "exec.run",
            Some(
                serde_json::to_value(ExecRunParams {
                    call_id: "c_nested_git_cwd".to_string(),
                    argv: vec!["pwd".to_string()],
                    cwd: "vendor/sub/.git".to_string(),
                    sandbox_profile: SandboxProfile::WorkspaceWrite,
                    network_mode: NetworkMode::Deny,
                    allow_git_write: false,
                    env: Default::default(),
                    timeout_ms: 5000,
                    max_output_bytes: 65536,
                })
                .unwrap(),
            ),
        )
        .unwrap(),
    ]);
    assert_eq!(resps.len(), 4);
    for (idx, resp) in resps.iter().enumerate().skip(1) {
        assert_eq!(
            resp.error.as_ref().unwrap().code,
            CODE_SANDBOX_PATH_DENIED,
            "expected CODE_SANDBOX_PATH_DENIED for req {idx}, got {resp:?}"
        );
    }
}

#[test]
fn fs_patch_mismatch_includes_nearby_lines_and_relocated_line_hint() {
    let tw = TempWorkspace::new("patch-hint");
    fs::write(
        tw.ws.join("sample.txt"),
        "alpha\nbeta\ngamma\ntarget_line\ndelta\nepsilon\n",
    )
    .unwrap();

    let resps = run_session(vec![
        init_frame(1, &tw.ws),
        Frame::request(
            RpcId::Int(2),
            "fs.patch",
            Some(
                serde_json::to_value(FsPatchParams {
                    call_id: "c_mismatch_hint".to_string(),
                    dry_run: false,
                    operations: vec![FsPatchOperation::Replace {
                        path: "sample.txt".to_string(),
                        expected_sha256: None,
                        hunks: vec![FsPatchHunk {
                            old_start: 2,
                            old_lines: 1,
                            old_text: "target_line".to_string(),
                            new_text: "updated_line".to_string(),
                        }],
                    }],
                })
                .unwrap(),
            ),
        )
        .unwrap(),
    ]);

    assert_eq!(resps.len(), 2);
    let err = resps[1].error.as_ref().expect("expected patch conflict");
    assert_eq!(err.code, CODE_PATCH_CONFLICT);
    assert!(
        err.message.contains("hint: exact oldText found at line 4"),
        "expected relocated line hint, got: {}",
        err.message
    );
    assert!(
        err.message.contains("2: beta") && err.message.contains("4: target_line"),
        "expected nearby numbered context lines, got: {}",
        err.message
    );

    // Multi-line old_text with mismatched old_lines still locates the exact line.
    let resps_multi = run_session(vec![
        init_frame(1, &tw.ws),
        Frame::request(
            RpcId::Int(2),
            "fs.patch",
            Some(
                serde_json::to_value(FsPatchParams {
                    call_id: "c_mismatch_multiline".to_string(),
                    dry_run: false,
                    operations: vec![FsPatchOperation::Replace {
                        path: "sample.txt".to_string(),
                        expected_sha256: None,
                        hunks: vec![FsPatchHunk {
                            old_start: 1,
                            old_lines: 1,
                            old_text: "target_line\ndelta".to_string(),
                            new_text: "updated_a\nupdated_b".to_string(),
                        }],
                    }],
                })
                .unwrap(),
            ),
        )
        .unwrap(),
    ]);
    let err_multi = resps_multi[1]
        .error
        .as_ref()
        .expect("expected patch conflict");
    assert!(
        err_multi
            .message
            .contains("hint: exact oldText found at line 4"),
        "expected relocated multi-line hint even when oldLines=1, got: {}",
        err_multi.message
    );
}

#[test]
fn oversized_json_response_returns_error_and_keeps_ipc_open() {
    let tw = TempWorkspace::new("oversized-response");
    // These valid UTF-8 control characters take six bytes each in JSON.
    fs::write(tw.ws.join("escaped.txt"), vec![0; 3 * 1024 * 1024]).unwrap();
    let frames = run_session(vec![
        init_frame(1, &tw.ws),
        Frame::request(
            RpcId::Int(2),
            "fs.read",
            Some(serde_json::json!({"path": "escaped.txt", "maxBytes": 4 * 1024 * 1024})),
        )
        .unwrap(),
        Frame::request(RpcId::Int(3), "runner.ping", None).unwrap(),
    ]);
    assert_eq!(frames.len(), 3);
    assert_eq!(frames[1].id, RpcId::Int(2));
    assert_eq!(frames[1].error.as_ref().unwrap().code, CODE_FRAME_TOO_LARGE);
    assert_eq!(frames[2].id, RpcId::Int(3));
    assert!(frames[2].result.is_some());
}

#[test]
fn runner_help_and_non_unicode_arguments() {
    use std::os::unix::ffi::OsStringExt;
    use std::process::Command;

    let runner = env!("CARGO_BIN_EXE_vask-runner");
    for flag in ["-h", "--help"] {
        let result = Command::new(runner).arg(flag).output().unwrap();
        assert!(result.status.success());
        assert!(String::from_utf8_lossy(&result.stdout).contains("Usage: vask-runner"));
    }
    let result = Command::new(runner)
        .arg(std::ffi::OsString::from_vec(vec![0xff]))
        .output()
        .unwrap();
    assert_eq!(result.status.code(), Some(2));
    assert!(String::from_utf8_lossy(&result.stderr).contains("non-UTF-8"));
}

#[test]
fn vaskignore_search_and_list_share_rules_and_reject_unsafe_files() {
    let tw = TempWorkspace::new("ignore");
    fs::create_dir(tw.ws.join("nested")).unwrap();
    for path in [
        "root.txt",
        "nested/root.txt",
        "nested/safe.log",
        "nested/hide.log",
        "nested/other.rs",
    ] {
        fs::write(tw.ws.join(path), "needle").unwrap();
    }
    symlink("nested/hide.log", tw.ws.join("alias")).unwrap();
    let ignore = tw.ws.join(".vaskignore");
    fs::write(
        &ignore,
        "# test\n/root.txt\n**/*.log\n!nested/safe.log\n*.rs\n",
    )
    .unwrap();
    let run = || {
        run_session(vec![init_frame(1,&tw.ws),
 Frame::request(RpcId::Int(2),"fs.search",Some(serde_json::json!({"query":"needle","mode":"literal","caseSensitive":true,"maxResults":50,"includeHidden":true}))).unwrap(),
 Frame::request(RpcId::Int(3),"fs.list",Some(serde_json::json!({"path":".","respectVaskignore":true}))).unwrap()])
    };
    let frames = run();
    let search: FsSearchResult = serde_json::from_value(frames[1].result.clone().unwrap()).unwrap();
    assert_eq!(
        search
            .matches
            .iter()
            .map(|m| m.path.as_str())
            .collect::<Vec<_>>(),
        ["nested/root.txt", "nested/safe.log"]
    );
    let list: FsListResult = serde_json::from_value(frames[2].result.clone().unwrap()).unwrap();
    assert_eq!(list.entries.len(), 3);
    assert_eq!(list.ignore_digest.unwrap().len(), 64);
    fs::write(&ignore, "nested/\n").unwrap();
    assert_eq!(
        run()[1].result.as_ref().unwrap()["matches"]
            .as_array()
            .unwrap()
            .len(),
        1
    );
    fs::write(&ignore, vec![b'x'; 65537]).unwrap();
    assert!(run()[1].error.is_some());
    fs::remove_file(&ignore).unwrap();
    symlink(tw.outside.join("file"), ignore).unwrap();
    let frames = run();
    assert!(frames[1].error.is_some() && frames[2].error.is_some());
}
