//! Sandboxed `exec.run` / `exec.cancel` execution, process-group signaling,
//! and UTF-8 / Base64 NDJSON output streaming.

use crate::crypto::base64_encode;
use crate::fs_ops::validate_exec_cwd;
use crate::ipc::{
    CODE_INVALID_PARAMS, CODE_SANDBOX_UNAVAILABLE, ERR_NAME_SANDBOX_UNAVAILABLE, ExecCancelParams,
    ExecCancelResult, ExecEncoding, ExecOutputParams, ExecRunParams, ExecRunResult, ExecStream,
    Frame, MAX_OUTPUT_CHUNK_BYTES, NetworkMode, RpcError, RpcId, SandboxProfile,
    write_ndjson_frame,
};
use crate::path_guard::WorkspaceRoot;
use serde_json::json;
use std::collections::HashMap;
use std::fs;
use std::io::{self, Read, Write};
use std::os::unix::fs::DirBuilderExt;
use std::os::unix::process::{CommandExt, ExitStatusExt};
use std::path::PathBuf;
use std::process::{Command, ExitStatus, Stdio};
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Condvar, Mutex};
use std::thread::{self, Scope, ScopedJoinHandle};
use std::time::{Duration, Instant};
use vask_sandbox::{
    ExecNetworkMode, ExecSandboxConfig, ExecSandboxProfile, SandboxPrepareError, SandboxProbe,
    prepare_sandbox,
};

const HARD_MAX_TIMEOUT_MS: u64 = 1_800_000;
const DEFAULT_TIMEOUT_GRACE_MS: u64 = 2_000;
static SCRATCH_SEQ: AtomicU64 = AtomicU64::new(1);

#[derive(Debug)]
struct ExecState {
    finished: Option<ExitStatus>,
    wait_failed: bool,
    active_pipes: usize,
    cancel_requested: bool,
    cancel_grace_ms: u64,
    timed_out: bool,
}

#[derive(Debug)]
struct ExecHandle {
    pgid: libc::pid_t,
    state: Mutex<ExecState>,
    cvar: Condvar,
}

impl ExecHandle {
    fn request_cancel(&self, grace_ms: u64) -> bool {
        let mut st = self.state.lock().unwrap_or_else(|e| e.into_inner());
        if (st.finished.is_some() || st.wait_failed) && st.active_pipes == 0 {
            return false;
        }
        st.cancel_requested = true;
        st.cancel_grace_ms = grace_ms;
        self.cvar.notify_all();
        true
    }

    fn mark_pipe_closed(&self) {
        let mut st = self.state.lock().unwrap_or_else(|e| e.into_inner());
        st.active_pipes = st.active_pipes.saturating_sub(1);
        self.cvar.notify_all();
    }

    fn force_kill_pgid(&self) {
        let st = self.state.lock().unwrap_or_else(|e| e.into_inner());
        if (st.finished.is_some() || st.wait_failed) && st.active_pipes == 0 {
            return;
        }
        drop(st);
        // SAFETY: `self.pgid` is a positive process group ID created via `setpgid(0, 0)`
        // and still active (unreaped or open pipes in process group).
        unsafe {
            let _ = libc::kill(-self.pgid, libc::SIGKILL);
        }
    }
}

struct ScratchDirGuard(PathBuf);

impl ScratchDirGuard {
    fn create() -> io::Result<Self> {
        let mut last_err = None;
        for _ in 0..8 {
            let seq = SCRATCH_SEQ.fetch_add(1, Ordering::Relaxed);
            let nanos = std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .map(|d| d.as_nanos())
                .unwrap_or(0);
            let dir = std::env::temp_dir()
                .join(format!("vask-exec-{}-{seq}-{nanos}", std::process::id()));
            match fs::DirBuilder::new().mode(0o700).create(&dir) {
                Ok(()) => return Ok(Self(dir)),
                Err(e) if e.kind() == io::ErrorKind::AlreadyExists => {
                    last_err = Some(e);
                }
                Err(e) => return Err(e),
            }
        }
        Err(last_err.unwrap_or_else(|| {
            io::Error::new(io::ErrorKind::AlreadyExists, "scratch dir collision")
        }))
    }

    fn path(&self) -> &PathBuf {
        &self.0
    }
}

impl Drop for ScratchDirGuard {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.0);
    }
}

#[derive(Default)]
pub struct ExecRegistry {
    active: Mutex<HashMap<String, Arc<ExecHandle>>>,
}

impl ExecRegistry {
    pub fn cancel(&self, params: ExecCancelParams) -> ExecCancelResult {
        let handle = {
            let map = self.active.lock().unwrap_or_else(|e| e.into_inner());
            map.get(&params.call_id).cloned()
        };
        let cancelling = match handle {
            Some(h) => h.request_cancel(params.grace_ms),
            None => false,
        };
        ExecCancelResult {
            call_id: params.call_id,
            cancelling,
        }
    }

    pub fn shutdown_all(&self) {
        let handles: Vec<Arc<ExecHandle>> = {
            let map = self.active.lock().unwrap_or_else(|e| e.into_inner());
            map.values().cloned().collect()
        };
        for h in handles {
            let _ = h.request_cancel(0);
            h.force_kill_pgid();
        }
    }
}

#[allow(clippy::too_many_arguments)]
pub fn start_exec_run<'scope, 'env, W: Write + Send + 'env>(
    scope: &'scope Scope<'scope, 'env>,
    workers: &mut Vec<ScopedJoinHandle<'scope, ()>>,
    req_id: RpcId,
    params: ExecRunParams,
    root: &WorkspaceRoot,
    probe: &SandboxProbe,
    allow_degraded_sandbox: bool,
    writer: Arc<Mutex<W>>,
    registry: Arc<ExecRegistry>,
) -> Result<(), RpcError> {
    if params.call_id.trim().is_empty() {
        return Err(RpcError::new(
            CODE_INVALID_PARAMS,
            "Invalid params: callId must not be empty",
        ));
    }
    if params.argv.is_empty() || params.argv[0].is_empty() {
        return Err(RpcError::new(
            CODE_INVALID_PARAMS,
            "Invalid params: argv must contain a non-empty executable",
        ));
    }
    if params.timeout_ms == 0 || params.timeout_ms > HARD_MAX_TIMEOUT_MS {
        return Err(RpcError::new(
            CODE_INVALID_PARAMS,
            format!("Invalid params: timeoutMs must be in 1..={HARD_MAX_TIMEOUT_MS}"),
        ));
    }
    if params.max_output_bytes == 0 {
        return Err(RpcError::new(
            CODE_INVALID_PARAMS,
            "Invalid params: maxOutputBytes must be positive",
        ));
    }

    {
        let map = registry.active.lock().unwrap_or_else(|e| e.into_inner());
        if map.contains_key(&params.call_id) {
            return Err(RpcError::new(
                CODE_INVALID_PARAMS,
                format!(
                    "Invalid params: callId {} is already active",
                    params.call_id
                ),
            ));
        }
    }

    let cwd_abs = validate_exec_cwd(
        root,
        &params.cwd,
        params.allow_git_write,
        params.sandbox_profile,
    )?;
    let scratch = ScratchDirGuard::create().map_err(|e| {
        RpcError::new(
            crate::ipc::CODE_INTERNAL_ERROR,
            format!("create per-run scratch dir: {e}"),
        )
    })?;

    let sandbox_cfg = ExecSandboxConfig {
        workspace_root: root.path().to_path_buf(),
        scratch_dir: scratch.path().clone(),
        profile: map_profile(params.sandbox_profile),
        network_mode: map_network_mode(params.network_mode),
        allow_git_write: params.allow_git_write,
        allow_degraded_sandbox,
        requested_env: params.env.clone(),
        allow_read_paths: Vec::new(),
    };

    let prepared = prepare_sandbox(&sandbox_cfg, probe).map_err(|err| match err {
        SandboxPrepareError::Unavailable { mechanism, reason } => RpcError::with_data(
            CODE_SANDBOX_UNAVAILABLE,
            format!("Sandbox unavailable ({reason}) and allowDegradedSandbox is false"),
            json!({
                "errorName": ERR_NAME_SANDBOX_UNAVAILABLE,
                "mechanism": mechanism,
            }),
        ),
        SandboxPrepareError::Setup(msg) => RpcError::new(
            crate::ipc::CODE_INTERNAL_ERROR,
            format!("sandbox setup failed: {msg}"),
        ),
    })?;

    let mut cmd = Command::new(&params.argv[0]);
    cmd.args(&params.argv[1..]);
    cmd.current_dir(&cwd_abs);
    cmd.env_clear();
    cmd.envs(
        prepared
            .sanitized_env
            .iter()
            .map(|(k, v)| (k.as_str(), v.as_str())),
    );
    cmd.stdin(Stdio::null());
    cmd.stdout(Stdio::piped());
    cmd.stderr(Stdio::piped());

    // SAFETY: `apply_in_pre_exec` performs only async-signal-safe syscalls between fork() and execve().
    unsafe {
        cmd.pre_exec(move || prepared.apply_in_pre_exec());
    }

    let started = Instant::now();
    let mut child = cmd.spawn().map_err(|e| {
        let code = if matches!(
            e.kind(),
            io::ErrorKind::NotFound | io::ErrorKind::PermissionDenied
        ) {
            CODE_INVALID_PARAMS
        } else {
            crate::ipc::CODE_INTERNAL_ERROR
        };
        RpcError::new(code, format!("failed to spawn {:?}: {e}", params.argv[0]))
    })?;
    drop(cmd);

    let pgid = i32::try_from(child.id()).unwrap_or(0);
    if pgid <= 0 {
        let _ = child.kill();
        let _ = child.wait();
        return Err(RpcError::new(
            crate::ipc::CODE_INTERNAL_ERROR,
            "spawned child has invalid pid",
        ));
    }

    let stdout_pipe = child.stdout.take();
    let stderr_pipe = child.stderr.take();
    let active_pipes = usize::from(stdout_pipe.is_some()) + usize::from(stderr_pipe.is_some());

    let handle = Arc::new(ExecHandle {
        pgid,
        state: Mutex::new(ExecState {
            finished: None,
            wait_failed: false,
            active_pipes,
            cancel_requested: false,
            cancel_grace_ms: DEFAULT_TIMEOUT_GRACE_MS,
            timed_out: false,
        }),
        cvar: Condvar::new(),
    });

    {
        let mut map = registry.active.lock().unwrap_or_else(|e| e.into_inner());
        map.insert(params.call_id.clone(), Arc::clone(&handle));
    }

    workers.retain(|h| !h.is_finished());

    let reg_for_worker = Arc::clone(&registry);
    let worker = scope.spawn(move || {
        // Ensure scratch dir remains alive until child and pipes finish.
        let _scratch_guard = scratch;
        let call_id = params.call_id;

        let seq = Arc::new(AtomicU64::new(1));
        let remaining_bytes = Arc::new(AtomicU64::new(params.max_output_bytes));
        let truncated = Arc::new(AtomicBool::new(false));

        let (final_status, timed_out, cancelled) = thread::scope(|inner| {
            let stdout_handle = stdout_pipe.map(|pipe| {
                let cid = call_id.clone();
                let w = Arc::clone(&writer);
                let s = Arc::clone(&seq);
                let rem = Arc::clone(&remaining_bytes);
                let trunc = Arc::clone(&truncated);
                let exec_h = Arc::clone(&handle);
                inner.spawn(move || {
                    pump_stream(pipe, cid, ExecStream::Stdout, w, s, rem, trunc);
                    exec_h.mark_pipe_closed();
                })
            });

            let stderr_handle = stderr_pipe.map(|pipe| {
                let cid = call_id.clone();
                let w = Arc::clone(&writer);
                let s = Arc::clone(&seq);
                let rem = Arc::clone(&remaining_bytes);
                let trunc = Arc::clone(&truncated);
                let exec_h = Arc::clone(&handle);
                inner.spawn(move || {
                    pump_stream(pipe, cid, ExecStream::Stderr, w, s, rem, trunc);
                    exec_h.mark_pipe_closed();
                })
            });

            // Reaper thread blocks in waitpid until child exits.
            let reaper_exec = Arc::clone(&handle);
            let reaper = inner.spawn(move || {
                let status = child.wait();
                let mut st = reaper_exec.state.lock().unwrap_or_else(|e| e.into_inner());
                match status {
                    Ok(exit_status) => st.finished = Some(exit_status),
                    Err(_) => st.wait_failed = true,
                }
                reaper_exec.cvar.notify_all();
            });

            // Monitor timeout & cancellation state machine.
            let deadline = started + Duration::from_millis(params.timeout_ms);
            let res = supervise_process_group(&handle, deadline);

            let _ = reaper.join();
            if let Some(h) = stdout_handle {
                let _ = h.join();
            }
            if let Some(h) = stderr_handle {
                let _ = h.join();
            }
            res
        });

        {
            let mut map = reg_for_worker
                .active
                .lock()
                .unwrap_or_else(|e| e.into_inner());
            map.remove(&call_id);
        }

        let duration_ms = u64::try_from(started.elapsed().as_millis()).unwrap_or(u64::MAX);
        let (exit_code, signal) = match final_status {
            Some(status) => match status.code() {
                Some(code) => (Some(code), None),
                None => (None, status.signal().map(signal_name)),
            },
            None => (None, Some("SIGKILL".to_string())),
        };

        let result = ExecRunResult {
            call_id,
            exit_code,
            signal,
            timed_out,
            cancelled,
            output_truncated: truncated.load(Ordering::Acquire),
            duration_ms,
        };

        if let Ok(val) = serde_json::to_value(result)
            && let Ok(frame) = Frame::response(req_id, val)
        {
            let mut guard = writer.lock().unwrap_or_else(|e| e.into_inner());
            let _ = write_ndjson_frame(&mut *guard, &frame);
        }
    });

    workers.push(worker);

    Ok(())
}

fn supervise_process_group(
    handle: &ExecHandle,
    deadline: Instant,
) -> (Option<ExitStatus>, bool, bool) {
    let mut st = handle.state.lock().unwrap_or_else(|e| e.into_inner());
    let mut sigterm_sent = false;
    let mut sigterm_deadline: Option<Instant> = None;
    let mut cancel_clamped = false;

    loop {
        if (st.finished.is_some() || st.wait_failed) && st.active_pipes == 0 {
            return (st.finished, st.timed_out, st.cancel_requested);
        }

        let now = Instant::now();
        if !sigterm_sent {
            if st.cancel_requested {
                sigterm_sent = true;
                let grace = st.cancel_grace_ms;
                // SAFETY: Sends SIGTERM to the isolated child process group `-pgid`.
                unsafe {
                    let _ = libc::kill(-handle.pgid, libc::SIGTERM);
                }
                if grace == 0 {
                    drop(st);
                    handle.force_kill_pgid();
                    st = handle.state.lock().unwrap_or_else(|e| e.into_inner());
                    sigterm_deadline = None;
                } else {
                    sigterm_deadline = Some(now + Duration::from_millis(grace));
                }
                continue;
            }
            if now >= deadline {
                st.timed_out = true;
                sigterm_sent = true;
                // SAFETY: Sends SIGTERM to the isolated child process group `-pgid`.
                unsafe {
                    let _ = libc::kill(-handle.pgid, libc::SIGTERM);
                }
                sigterm_deadline = Some(now + Duration::from_millis(DEFAULT_TIMEOUT_GRACE_MS));
                continue;
            }
            let wait_dur = deadline.saturating_duration_since(now);
            let (guard, _) = handle
                .cvar
                .wait_timeout(st, wait_dur)
                .unwrap_or_else(|e| e.into_inner());
            st = guard;
        } else if let Some(kill_at) = sigterm_deadline {
            // If cancel arrived during timeout grace, clamp the deadline once.
            let effective_kill_at = if st.cancel_requested && !cancel_clamped {
                cancel_clamped = true;
                let clamped = kill_at.min(now + Duration::from_millis(st.cancel_grace_ms));
                sigterm_deadline = Some(clamped);
                clamped
            } else {
                kill_at
            };
            if now >= effective_kill_at {
                drop(st);
                handle.force_kill_pgid();
                st = handle.state.lock().unwrap_or_else(|e| e.into_inner());
                sigterm_deadline = None;
                continue;
            }
            let wait_dur = effective_kill_at.saturating_duration_since(now);
            let (guard, _) = handle
                .cvar
                .wait_timeout(st, wait_dur)
                .unwrap_or_else(|e| e.into_inner());
            st = guard;
        } else {
            // SIGKILL already sent; wait for reaper and pipe EOF.
            st = handle.cvar.wait(st).unwrap_or_else(|e| e.into_inner());
        }
    }
}

fn pump_stream<R: Read, W: Write>(
    mut reader: R,
    call_id: String,
    stream: ExecStream,
    writer: Arc<Mutex<W>>,
    seq: Arc<AtomicU64>,
    remaining_bytes: Arc<AtomicU64>,
    truncated: Arc<AtomicBool>,
) {
    let mut buf = vec![0u8; MAX_OUTPUT_CHUNK_BYTES];
    let mut utf8_carry: Vec<u8> = Vec::with_capacity(4);

    loop {
        let max_read = MAX_OUTPUT_CHUNK_BYTES
            .saturating_sub(utf8_carry.len())
            .max(1);
        let n = match reader.read(&mut buf[..max_read]) {
            Ok(0) => break,
            Ok(n) => n,
            Err(e) if e.kind() == io::ErrorKind::Interrupted => continue,
            Err(_) => break,
        };

        // Charge output budget ONLY for newly read bytes `n` (carry was already accounted for).
        let reserved = reserve_output_budget(&remaining_bytes, n);
        if reserved == 0 {
            truncated.store(true, Ordering::Release);
            continue;
        }
        if reserved < n {
            truncated.store(true, Ordering::Release);
        }

        let mut data = Vec::with_capacity(utf8_carry.len() + reserved);
        if !utf8_carry.is_empty() {
            data.extend_from_slice(&utf8_carry);
            utf8_carry.clear();
        }
        data.extend_from_slice(&buf[..reserved]);

        // Emit up to MAX_OUTPUT_CHUNK_BYTES; any remainder stays in utf8_carry for next iteration.
        let mut overflow = Vec::new();
        let slice = if data.len() > MAX_OUTPUT_CHUNK_BYTES {
            overflow = data.split_off(MAX_OUTPUT_CHUNK_BYTES);
            data.as_slice()
        } else {
            data.as_slice()
        };

        match std::str::from_utf8(slice) {
            Ok(text) => {
                emit_output_chunk(&call_id, stream, ExecEncoding::Utf8, text, &writer, &seq);
                utf8_carry = overflow;
            }
            Err(err) => {
                if err.error_len().is_none() && !truncated.load(Ordering::Acquire) {
                    let valid = err.valid_up_to();
                    if valid > 0
                        && let Ok(text) = std::str::from_utf8(&slice[..valid])
                    {
                        emit_output_chunk(
                            &call_id,
                            stream,
                            ExecEncoding::Utf8,
                            text,
                            &writer,
                            &seq,
                        );
                    }
                    utf8_carry.extend_from_slice(&slice[valid..]);
                    utf8_carry.extend_from_slice(&overflow);
                } else {
                    let b64 = base64_encode(slice);
                    emit_output_chunk(&call_id, stream, ExecEncoding::Base64, &b64, &writer, &seq);
                    utf8_carry = overflow;
                }
            }
        }
    }

    // Flush any remaining carry (already accounted for in budget).
    for chunk in utf8_carry.chunks(MAX_OUTPUT_CHUNK_BYTES) {
        match std::str::from_utf8(chunk) {
            Ok(text) => {
                emit_output_chunk(&call_id, stream, ExecEncoding::Utf8, text, &writer, &seq);
            }
            Err(_) => {
                let b64 = base64_encode(chunk);
                emit_output_chunk(&call_id, stream, ExecEncoding::Base64, &b64, &writer, &seq);
            }
        }
    }
}

fn reserve_output_budget(remaining: &AtomicU64, wanted: usize) -> usize {
    let wanted_u64 = wanted as u64;
    let mut cur = remaining.load(Ordering::Acquire);
    loop {
        if cur == 0 {
            return 0;
        }
        let take = cur.min(wanted_u64);
        match remaining.compare_exchange_weak(cur, cur - take, Ordering::AcqRel, Ordering::Acquire)
        {
            Ok(_) => return usize::try_from(take).unwrap_or(0),
            Err(actual) => cur = actual,
        }
    }
}

fn emit_output_chunk<W: Write>(
    call_id: &str,
    stream: ExecStream,
    encoding: ExecEncoding,
    data: &str,
    writer: &Arc<Mutex<W>>,
    seq: &AtomicU64,
) {
    let mut guard = writer.lock().unwrap_or_else(|e| e.into_inner());
    let chunk_seq = seq.fetch_add(1, Ordering::Relaxed);
    let notif = ExecOutputParams {
        call_id: call_id.to_string(),
        seq: chunk_seq,
        stream,
        encoding,
        data: data.to_string(),
    };
    if let Ok(val) = serde_json::to_value(notif)
        && let Ok(frame) = Frame::notification("exec.output", Some(val))
    {
        let _ = write_ndjson_frame(&mut *guard, &frame);
    }
}

fn map_profile(p: SandboxProfile) -> ExecSandboxProfile {
    match p {
        SandboxProfile::ReadOnly => ExecSandboxProfile::ReadOnly,
        SandboxProfile::WorkspaceWrite => ExecSandboxProfile::WorkspaceWrite,
        SandboxProfile::UnrestrictedHost => ExecSandboxProfile::UnrestrictedHost,
    }
}

fn map_network_mode(m: NetworkMode) -> ExecNetworkMode {
    match m {
        NetworkMode::Deny => ExecNetworkMode::Deny,
        NetworkMode::LocalhostOnly => ExecNetworkMode::LocalhostOnly,
        NetworkMode::ProxyAllowlist => ExecNetworkMode::ProxyAllowlist,
        NetworkMode::Allow => ExecNetworkMode::Allow,
    }
}

fn signal_name(sig: i32) -> String {
    match sig {
        libc::SIGHUP => "SIGHUP".to_string(),
        libc::SIGINT => "SIGINT".to_string(),
        libc::SIGQUIT => "SIGQUIT".to_string(),
        libc::SIGILL => "SIGILL".to_string(),
        libc::SIGABRT => "SIGABRT".to_string(),
        libc::SIGFPE => "SIGFPE".to_string(),
        libc::SIGKILL => "SIGKILL".to_string(),
        libc::SIGSEGV => "SIGSEGV".to_string(),
        libc::SIGPIPE => "SIGPIPE".to_string(),
        libc::SIGALRM => "SIGALRM".to_string(),
        libc::SIGTERM => "SIGTERM".to_string(),
        other => format!("SIG{other}"),
    }
}
