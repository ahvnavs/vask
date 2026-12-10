use crate::exec_ops::{ExecRegistry, start_exec_run};
use crate::fs_ops::{handle_fs_list, handle_fs_patch, handle_fs_read, handle_fs_search};
use crate::ipc::{
    CODE_INVALID_PARAMS, CODE_INVALID_REQUEST, CODE_METHOD_NOT_FOUND, CODE_PROTOCOL_MISMATCH,
    CODE_SANDBOX_UNAVAILABLE, ERR_NAME_PROTOCOL_MISMATCH, ERR_NAME_SANDBOX_UNAVAILABLE,
    ExecCancelParams, ExecRunParams, Frame, FrameError, FrameKind, FsListParams, FsPatchParams,
    FsReadParams, FsSearchParams, InitializeRunnerParams, InitializeRunnerResult, PROTOCOL_VERSION,
    RpcError, RpcId, RunnerCapabilities, RunnerPingResult, encode_ndjson_line, read_ndjson_frame,
    write_ndjson_frame,
};
use crate::path_guard::WorkspaceRoot;
use serde_json::json;
use std::io::{self, BufRead, Write};
use std::path::Path;
use std::sync::{Arc, Mutex};
use std::thread::{self, Scope, ScopedJoinHandle};
use std::time::Instant;
use vask_sandbox::{SandboxProbe, probe_sandbox};

pub struct RunnerServer {
    started_at: Instant,
    initialized: bool,
    workspace_root: Option<WorkspaceRoot>,
    sandbox_probe: Option<SandboxProbe>,
    allow_degraded_flag: bool,
    effective_allow_degraded: bool,
    exec_registry: Arc<ExecRegistry>,
}

impl RunnerServer {
    pub fn new(allow_degraded_flag: bool) -> Self {
        Self {
            started_at: Instant::now(),
            initialized: false,
            workspace_root: None,
            sandbox_probe: None,
            allow_degraded_flag,
            effective_allow_degraded: allow_degraded_flag,
            exec_registry: Arc::new(ExecRegistry::default()),
        }
    }

    pub fn workspace_root(&self) -> Option<&Path> {
        self.workspace_root.as_ref().map(|w| w.path())
    }

    pub fn serve<R: BufRead, W: Write + Send>(
        &mut self,
        mut reader: R,
        writer: W,
    ) -> io::Result<()> {
        self.serve_with_probe(&mut reader, writer, probe_sandbox)
    }

    pub fn serve_with_probe<R: BufRead, W: Write + Send, F: Fn() -> SandboxProbe>(
        &mut self,
        reader: &mut R,
        writer: W,
        probe_fn: F,
    ) -> io::Result<()> {
        let shared_writer = Arc::new(Mutex::new(writer));
        thread::scope(|scope| {
            let mut workers: Vec<ScopedJoinHandle<'_, ()>> = Vec::new();
            let loop_res = self.serve_loop(scope, &mut workers, reader, &shared_writer, &probe_fn);
            self.exec_registry.shutdown_all();
            for w in workers {
                let _ = w.join();
            }
            loop_res
        })
    }

    fn serve_loop<'scope, 'env, R: BufRead, W: Write + Send + 'env, F: Fn() -> SandboxProbe>(
        &mut self,
        scope: &'scope Scope<'scope, 'env>,
        workers: &mut Vec<ScopedJoinHandle<'scope, ()>>,
        reader: &mut R,
        shared_writer: &Arc<Mutex<W>>,
        probe_fn: &F,
    ) -> io::Result<()> {
        loop {
            match read_ndjson_frame(reader) {
                Ok(None) => return Ok(()),
                Ok(Some((frame, _kind))) => {
                    if let Some(resp) =
                        self.handle_frame(scope, workers, frame, shared_writer, probe_fn)
                    {
                        let write_res = {
                            let mut guard = shared_writer.lock().unwrap_or_else(|e| e.into_inner());
                            write_response(&mut *guard, &resp)
                        };
                        if let Err(err) = write_res {
                            if err.kind() == io::ErrorKind::BrokenPipe {
                                return Ok(());
                            }
                            return Err(err);
                        }
                    }
                }
                Err(FrameError::Io { kind, message }) => {
                    return Err(io::Error::new(kind, message));
                }
                Err(err) => {
                    if let Ok(resp) = Frame::error_response(err.response_id(), err.to_rpc_error()) {
                        let write_res = {
                            let mut guard = shared_writer.lock().unwrap_or_else(|e| e.into_inner());
                            write_ndjson_frame(&mut *guard, &resp)
                        };
                        if let Err(werr) = write_res {
                            if werr.kind() == io::ErrorKind::BrokenPipe {
                                return Ok(());
                            }
                            return Err(werr);
                        }
                    }
                }
            }
        }
    }

    fn handle_frame<'scope, 'env, W: Write + Send + 'env, F: Fn() -> SandboxProbe>(
        &mut self,
        scope: &'scope Scope<'scope, 'env>,
        workers: &mut Vec<ScopedJoinHandle<'scope, ()>>,
        frame: Frame,
        shared_writer: &Arc<Mutex<W>>,
        probe_fn: &F,
    ) -> Option<Frame> {
        let kind = match frame.classify() {
            Ok(k) => k,
            Err(err) => {
                return Frame::error_response(err.response_id(), err.to_rpc_error()).ok();
            }
        };

        match kind {
            FrameKind::Notification | FrameKind::Response | FrameKind::ErrorResponse => None,
            FrameKind::Request => {
                let id = frame.id;
                let method = frame.method.unwrap_or_default();
                match self.dispatch(
                    scope,
                    workers,
                    &method,
                    id.clone(),
                    frame.params,
                    shared_writer,
                    probe_fn,
                ) {
                    Ok(Some(result)) => Frame::response(id, result).ok(),
                    Ok(None) => None, // Async request (exec.run) writes its own response frame.
                    Err(rpc_err) => Frame::error_response(id, rpc_err).ok(),
                }
            }
        }
    }

    #[allow(clippy::too_many_arguments)]
    fn dispatch<'scope, 'env, W: Write + Send + 'env, F: Fn() -> SandboxProbe>(
        &mut self,
        scope: &'scope Scope<'scope, 'env>,
        workers: &mut Vec<ScopedJoinHandle<'scope, ()>>,
        method: &str,
        req_id: RpcId,
        params: Option<serde_json::Value>,
        shared_writer: &Arc<Mutex<W>>,
        probe_fn: &F,
    ) -> Result<Option<serde_json::Value>, RpcError> {
        match method {
            "runner.ping" => {
                if let Some(val) = params
                    && !val.is_object()
                    && !val.is_null()
                {
                    return Err(RpcError::new(
                        CODE_INVALID_PARAMS,
                        "Invalid params: runner.ping expects an object",
                    ));
                }
                let uptime_ms =
                    u64::try_from(self.started_at.elapsed().as_millis()).unwrap_or(u64::MAX);
                let val = serde_json::to_value(RunnerPingResult {
                    ok: true,
                    uptime_ms,
                })
                .map_err(|e| RpcError::new(CODE_INVALID_PARAMS, e.to_string()))?;
                Ok(Some(val))
            }
            "initialize" => self.handle_initialize(params, probe_fn).map(Some),
            _ => {
                if !self.initialized {
                    return Err(RpcError::new(
                        CODE_INVALID_REQUEST,
                        "Invalid Request: initialize must succeed before calling domain methods",
                    ));
                }
                match method {
                    "fs.read" => {
                        let p: FsReadParams = parse_params(params, "fs.read")?;
                        let root = self.require_workspace_root()?;
                        let res = handle_fs_read(root, p)?;
                        to_json_some(res)
                    }
                    "fs.list" => {
                        let p: FsListParams = parse_params(params, "fs.list")?;
                        let root = self.require_workspace_root()?;
                        let res = handle_fs_list(root, p)?;
                        to_json_some(res)
                    }
                    "fs.search" => {
                        let p: FsSearchParams = parse_params(params, "fs.search")?;
                        let root = self.require_workspace_root()?;
                        let res = handle_fs_search(root, p)?;
                        to_json_some(res)
                    }
                    "fs.patch" => {
                        let p: FsPatchParams = parse_params(params, "fs.patch")?;
                        let root = self.require_workspace_root()?;
                        let res = handle_fs_patch(root, p)?;
                        to_json_some(res)
                    }
                    "exec.run" => {
                        let p: ExecRunParams = parse_params(params, "exec.run")?;
                        let root = self.require_workspace_root()?;
                        let probe = self.sandbox_probe.as_ref().ok_or_else(|| {
                            RpcError::new(CODE_INVALID_REQUEST, "sandbox probe missing")
                        })?;
                        start_exec_run(
                            scope,
                            workers,
                            req_id,
                            p,
                            root,
                            probe,
                            self.effective_allow_degraded,
                            Arc::clone(shared_writer),
                            Arc::clone(&self.exec_registry),
                        )?;
                        Ok(None)
                    }
                    "exec.cancel" => {
                        let p: ExecCancelParams = parse_params(params, "exec.cancel")?;
                        if p.call_id.trim().is_empty() {
                            return Err(RpcError::new(
                                CODE_INVALID_PARAMS,
                                "Invalid params: callId must not be empty",
                            ));
                        }
                        let res = self.exec_registry.cancel(p);
                        to_json_some(res)
                    }
                    _ => Err(RpcError::new(
                        CODE_METHOD_NOT_FOUND,
                        format!("Method not found: {method}"),
                    )),
                }
            }
        }
    }

    fn require_workspace_root(&self) -> Result<&WorkspaceRoot, RpcError> {
        self.workspace_root.as_ref().ok_or_else(|| {
            RpcError::new(
                CODE_INVALID_REQUEST,
                "Invalid Request: workspaceRoot is not initialized",
            )
        })
    }

    fn handle_initialize<F: Fn() -> SandboxProbe>(
        &mut self,
        params: Option<serde_json::Value>,
        probe_fn: &F,
    ) -> Result<serde_json::Value, RpcError> {
        if self.initialized {
            return Err(RpcError::new(
                CODE_INVALID_REQUEST,
                "Invalid Request: runner is already initialized",
            ));
        }

        let raw_params = params.ok_or_else(|| {
            RpcError::new(
                CODE_INVALID_PARAMS,
                "Invalid params: missing initialize params",
            )
        })?;
        let parsed: InitializeRunnerParams = serde_json::from_value(raw_params)
            .map_err(|e| RpcError::new(CODE_INVALID_PARAMS, format!("Invalid params: {e}")))?;

        if !is_compatible_major(&parsed.protocol_version, PROTOCOL_VERSION) {
            return Err(RpcError::with_data(
                CODE_PROTOCOL_MISMATCH,
                format!(
                    "Incompatible protocol version: expected 1.x, got {}",
                    parsed.protocol_version
                ),
                json!({
                    "errorName": ERR_NAME_PROTOCOL_MISMATCH,
                    "expected": PROTOCOL_VERSION,
                    "received": parsed.protocol_version,
                }),
            ));
        }

        if parsed.workspace_root.trim().is_empty()
            || !Path::new(&parsed.workspace_root).is_absolute()
        {
            return Err(RpcError::new(
                CODE_INVALID_PARAMS,
                "Invalid params: workspaceRoot must be a non-empty absolute path",
            ));
        }

        let probe = probe_fn();
        let allow_degraded = self.allow_degraded_flag || parsed.allow_degraded_sandbox;
        let fully_available = probe.is_fully_available();

        if !fully_available && !allow_degraded {
            return Err(RpcError::with_data(
                CODE_SANDBOX_UNAVAILABLE,
                format!(
                    "Sandbox unavailable ({}) and allowDegradedSandbox is false",
                    probe.degraded_reason.as_deref().unwrap_or("unknown")
                ),
                json!({
                    "errorName": ERR_NAME_SANDBOX_UNAVAILABLE,
                    "mechanism": probe.missing_mechanism(),
                }),
            ));
        }

        let root = WorkspaceRoot::open(Path::new(&parsed.workspace_root)).map_err(|e| {
            RpcError::new(
                CODE_INVALID_PARAMS,
                format!("Invalid params: workspaceRoot inaccessible: {e}"),
            )
        })?;

        self.initialized = true;
        self.effective_allow_degraded = allow_degraded;
        self.workspace_root = Some(root);
        self.sandbox_probe = Some(probe.clone());

        let result = InitializeRunnerResult {
            protocol_version: PROTOCOL_VERSION.to_string(),
            runner_version: env!("CARGO_PKG_VERSION").to_string(),
            platform: format!("{}-{}", std::env::consts::OS, std::env::consts::ARCH),
            degraded_sandbox: !fully_available,
            degraded_reason: if fully_available {
                None
            } else {
                probe.degraded_reason
            },
            capabilities: RunnerCapabilities {
                landlock_abi: probe.capabilities.landlock_abi,
                seccomp: probe.capabilities.seccomp,
                net_namespace: probe.capabilities.net_namespace,
                git_read_only_protected: probe.capabilities.git_read_only_protected,
            },
        };

        serde_json::to_value(result).map_err(|e| RpcError::new(CODE_INVALID_PARAMS, e.to_string()))
    }
}

fn parse_params<T: serde::de::DeserializeOwned>(
    params: Option<serde_json::Value>,
    method: &str,
) -> Result<T, RpcError> {
    let raw = params.ok_or_else(|| {
        RpcError::new(
            CODE_INVALID_PARAMS,
            format!("Invalid params: missing {method} params"),
        )
    })?;
    serde_json::from_value(raw)
        .map_err(|e| RpcError::new(CODE_INVALID_PARAMS, format!("Invalid params: {e}")))
}

fn to_json_some<T: serde::Serialize>(val: T) -> Result<Option<serde_json::Value>, RpcError> {
    serde_json::to_value(val)
        .map(Some)
        .map_err(|e| RpcError::new(CODE_INVALID_PARAMS, e.to_string()))
}

fn is_compatible_major(peer: &str, current: &str) -> bool {
    let Some((peer_major, peer_minor)) = peer.split_once('.') else {
        return false;
    };
    let Some((cur_major, _)) = current.split_once('.') else {
        return false;
    };
    !peer_minor.is_empty()
        && peer_minor.chars().all(|c| c.is_ascii_digit())
        && peer_major == cur_major
}

fn write_response<W: Write>(writer: &mut W, response: &Frame) -> io::Result<()> {
    let encoded = match encode_ndjson_line(response) {
        Ok(encoded) => encoded,
        Err(FrameError::TooLarge) => {
            let error = FrameError::TooLarge.to_rpc_error();
            let fallback = Frame::error_response(response.id.clone(), error.clone())
                .and_then(|frame| encode_ndjson_line(&frame))
                .or_else(|_| {
                    Frame::error_response(RpcId::Null, error)
                        .and_then(|frame| encode_ndjson_line(&frame))
                });
            fallback
                .map_err(|err| io::Error::new(io::ErrorKind::InvalidData, format!("{err:?}")))?
        }
        Err(err) => {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                format!("{err:?}"),
            ));
        }
    };
    writer.write_all(&encoded)?;
    writer.flush()
}
