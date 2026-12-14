//! Linux Landlock + `seccomp-bpf` + user/mount-namespace sandbox enforcement for `vask-runner`.

use std::collections::{BTreeMap, HashSet};
use std::ffi::CString;
use std::io;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};

#[cfg(target_os = "linux")]
use std::os::fd::{AsRawFd, OwnedFd};

static PROBE_SEQ: AtomicU64 = AtomicU64::new(1);

/// Sandbox filesystem profile matching `docs/SPEC-IPC.md`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ExecSandboxProfile {
    ReadOnly,
    WorkspaceWrite,
    UnrestrictedHost,
}

/// Network egress policy matching `docs/SPEC-IPC.md`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ExecNetworkMode {
    Deny,
    LocalhostOnly,
    ProxyAllowlist,
    Allow,
}

/// Runtime sandbox capability detection result returned by [`probe_sandbox`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SandboxCapabilities {
    /// Highest Landlock ABI version supported by the running kernel (0 if unavailable).
    pub landlock_abi: i32,
    /// True if kernel seccomp-bpf filtering is available and BPF compilation succeeds.
    pub seccomp: bool,
    /// True if isolated `CLONE_NEWNET` network namespaces are active (deferred to v0.2).
    pub net_namespace: bool,
    /// True ONLY when `exec.run` can actually enforce read-only `.git` inside a writable
    /// workspace (requires Landlock + unprivileged user/mount namespace RO bind mount).
    pub git_read_only_protected: bool,
}

/// Complete sandbox probe report including any degradation reason.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SandboxProbe {
    pub capabilities: SandboxCapabilities,
    pub degraded_reason: Option<String>,
}

impl SandboxProbe {
    /// Returns true when both mandatory v0.1 sandbox mechanisms (Landlock + seccomp-bpf) are active.
    pub fn is_fully_available(&self) -> bool {
        self.capabilities.landlock_abi > 0 && self.capabilities.seccomp
    }

    /// Returns the primary missing mechanism name when unavailable ("landlock" or "seccomp").
    pub fn missing_mechanism(&self) -> &'static str {
        if self.capabilities.landlock_abi <= 0 {
            "landlock"
        } else {
            "seccomp"
        }
    }
}

/// Configuration for preparing a per-`exec.run` kernel sandbox BEFORE `fork()`.
#[derive(Debug, Clone)]
pub struct ExecSandboxConfig {
    pub workspace_root: PathBuf,
    pub scratch_dir: PathBuf,
    pub profile: ExecSandboxProfile,
    pub network_mode: ExecNetworkMode,
    pub allow_git_write: bool,
    pub allow_degraded_sandbox: bool,
    pub requested_env: BTreeMap<String, String>,
    pub allow_read_paths: Vec<PathBuf>,
}

/// Failure when preparing a sandbox before `fork()`.
#[derive(Debug, Clone)]
pub enum SandboxPrepareError {
    Unavailable {
        mechanism: &'static str,
        reason: String,
    },
    Setup(String),
}

impl std::fmt::Display for SandboxPrepareError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Unavailable { reason, .. } => write!(f, "{reason}"),
            Self::Setup(msg) => write!(f, "{msg}"),
        }
    }
}

/// Pre-built kernel sandbox artifacts ready for async-signal-safe application in `pre_exec`.
pub struct PreparedSandbox {
    #[cfg(target_os = "linux")]
    landlock_fd: Option<OwnedFd>,
    #[cfg(target_os = "linux")]
    bpf_program: Option<seccompiler::BpfProgram>,
    #[cfg(target_os = "linux")]
    clone3_enosys_bpf: Option<seccompiler::BpfProgram>,
    #[cfg(target_os = "linux")]
    git_ro_bind_mounts: Vec<(std::os::fd::OwnedFd, CString, libc::c_ulong)>,
    #[cfg(target_os = "linux")]
    uid_map_line: CString,
    #[cfg(target_os = "linux")]
    gid_map_line: CString,
    pub sanitized_env: Vec<(String, String)>,
}

impl PreparedSandbox {
    /// Applies process-group isolation, optional `.git` RO bind mount, `PR_SET_NO_NEW_PRIVS`,
    /// Landlock ruleset, and `seccomp-bpf` filters using strictly async-signal-safe syscalls.
    ///
    /// # Safety
    /// Must only be called in the child process between `fork()` and `execve()` (via
    /// `CommandExt::pre_exec`). Performs zero heap allocations, locks, or stdio operations.
    #[cfg(target_os = "linux")]
    pub unsafe fn apply_in_pre_exec(&self) -> io::Result<()> {
        // 1. Place child in its own process group so exec.cancel / timeout kills the entire tree.
        // SAFETY: `setpgid(0, 0)` is async-signal-safe per POSIX.1-2008.
        if unsafe { libc::setpgid(0, 0) } != 0 {
            return Err(io::Error::last_os_error());
        }

        // 2. If user+mount namespace `.git` read-only bind mounts are enabled, apply before Landlock.
        if !self.git_ro_bind_mounts.is_empty() {
            // SAFETY: Uses only raw syscalls (`unshare`, `open`, `write`, `close`, `mount`).
            unsafe {
                apply_git_ro_bind_mounts(
                    &self.git_ro_bind_mounts,
                    &self.uid_map_line,
                    &self.gid_map_line,
                )?;
            }
        }

        // 3. Disable privilege escalation (required for both Landlock and unprivileged seccomp).
        // SAFETY: `prctl(PR_SET_NO_NEW_PRIVS, 1, ...)` takes only integer arguments.
        if unsafe { libc::prctl(libc::PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) } != 0 {
            return Err(io::Error::last_os_error());
        }

        // 4. Enforce pre-built Landlock ruleset.
        if let Some(fd) = &self.landlock_fd {
            // SAFETY: `SYS_landlock_restrict_self` is async-signal-safe and takes a valid ruleset FD.
            let rc =
                unsafe { libc::syscall(libc::SYS_landlock_restrict_self, fd.as_raw_fd(), 0u32) };
            if rc != 0 {
                return Err(io::Error::last_os_error());
            }
        }

        // 5. Enforce pre-compiled seccomp-bpf filters immediately before execve.
        if let Some(bpf) = &self.bpf_program {
            // SAFETY: `bpf` is an immutable pre-allocated BpfProgram validated <= u16::MAX.
            unsafe { install_bpf_raw(bpf)? };
        }
        if let Some(clone3_bpf) = &self.clone3_enosys_bpf {
            // SAFETY: `clone3_bpf` is an immutable pre-allocated BpfProgram validated <= u16::MAX.
            unsafe { install_bpf_raw(clone3_bpf)? };
        }

        Ok(())
    }

    #[cfg(not(target_os = "linux"))]
    pub unsafe fn apply_in_pre_exec(&self) -> io::Result<()> {
        Ok(())
    }
}

#[cfg(target_os = "linux")]
unsafe fn install_bpf_raw(bpf: &seccompiler::BpfProgram) -> io::Result<()> {
    #[repr(C)]
    struct SockFprog {
        len: libc::c_ushort,
        filter: *const seccompiler::sock_filter,
    }
    let prog = SockFprog {
        len: bpf.len() as libc::c_ushort,
        filter: bpf.as_ptr(),
    };
    // SAFETY: `prog` points to immutable pre-allocated `BpfProgram` words valid across fork.
    let rc = unsafe {
        libc::syscall(
            libc::SYS_seccomp,
            libc::SECCOMP_SET_MODE_FILTER,
            0usize,
            std::ptr::addr_of!(prog),
        )
    };
    if rc != 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(())
}

/// Probes host kernel support for Linux Landlock, seccomp-bpf, and unprivileged user+mount
/// namespaces without mutating the long-lived `vask-runner` process state.
pub fn probe_sandbox() -> SandboxProbe {
    #[cfg(target_os = "linux")]
    {
        let (landlock_abi, landlock_err) = probe_landlock_abi();
        let (seccomp, seccomp_err) = probe_seccomp_bpf();
        let user_mount_ns = probe_user_mount_namespace();

        let mut reasons = Vec::new();
        if landlock_abi <= 0 {
            reasons.push(landlock_err.unwrap_or_else(|| "landlock unavailable".to_string()));
        }
        if !seccomp {
            reasons.push(seccomp_err.unwrap_or_else(|| "seccomp-bpf unavailable".to_string()));
        }

        let degraded_reason = if reasons.is_empty() {
            None
        } else {
            Some(reasons.join("; "))
        };

        SandboxProbe {
            capabilities: SandboxCapabilities {
                landlock_abi: landlock_abi.max(0),
                seccomp,
                net_namespace: false,
                // Honest reporting: Landlock alone cannot carve a RO .git inside a RW parent;
                // requires both Landlock and unprivileged user+mount namespace RO bind mount.
                git_read_only_protected: landlock_abi > 0 && user_mount_ns,
            },
            degraded_reason,
        }
    }

    #[cfg(not(target_os = "linux"))]
    {
        SandboxProbe {
            capabilities: SandboxCapabilities {
                landlock_abi: 0,
                seccomp: false,
                net_namespace: false,
                git_read_only_protected: false,
            },
            degraded_reason: Some(
                "Linux Landlock and seccomp-bpf are only supported on Linux".to_string(),
            ),
        }
    }
}

/// Prepares the Landlock ruleset FD, compiled `seccomp-bpf` filters, `.git` RO mount spec,
/// and sanitized environment variables BEFORE `fork()`.
pub fn prepare_sandbox(
    config: &ExecSandboxConfig,
    probe: &SandboxProbe,
) -> Result<PreparedSandbox, SandboxPrepareError> {
    let sanitized_env = build_sanitized_env(&config.scratch_dir, &config.requested_env);

    #[cfg(not(target_os = "linux"))]
    {
        if !config.allow_degraded_sandbox {
            return Err(SandboxPrepareError::Unavailable {
                mechanism: "landlock",
                reason: "Linux sandbox is only supported on Linux".to_string(),
            });
        }
        return Ok(PreparedSandbox { sanitized_env });
    }

    #[cfg(target_os = "linux")]
    {
        let need_landlock = config.profile != ExecSandboxProfile::UnrestrictedHost;
        let landlock_fd = if need_landlock {
            if probe.capabilities.landlock_abi <= 0 {
                if !config.allow_degraded_sandbox {
                    return Err(SandboxPrepareError::Unavailable {
                        mechanism: "landlock",
                        reason: probe
                            .degraded_reason
                            .clone()
                            .unwrap_or_else(|| "landlock unavailable".to_string()),
                    });
                }
                None
            } else {
                Some(
                    build_landlock_ruleset_fd(
                        probe.capabilities.landlock_abi,
                        &config.workspace_root,
                        &config.scratch_dir,
                        config.profile,
                        config.network_mode,
                        &config.allow_read_paths,
                    )
                    .map_err(SandboxPrepareError::Setup)?,
                )
            }
        } else {
            None
        };

        if matches!(
            config.network_mode,
            ExecNetworkMode::LocalhostOnly | ExecNetworkMode::ProxyAllowlist
        ) && !config.allow_degraded_sandbox
        {
            return Err(SandboxPrepareError::Unavailable {
                mechanism: "egress",
                reason: format!(
                    "networkMode {:?} is not supported without dedicated network namespace/proxy",
                    config.network_mode
                ),
            });
        }

        // Fail closed on network egress if LocalhostOnly/ProxyAllowlist is run under degraded mode.
        let deny_network = config.network_mode != ExecNetworkMode::Allow;
        let need_seccomp = config.profile != ExecSandboxProfile::UnrestrictedHost || deny_network;
        let (bpf_program, clone3_enosys_bpf) = if need_seccomp {
            if !probe.capabilities.seccomp {
                if !config.allow_degraded_sandbox {
                    return Err(SandboxPrepareError::Unavailable {
                        mechanism: "seccomp",
                        reason: probe
                            .degraded_reason
                            .clone()
                            .unwrap_or_else(|| "seccomp-bpf unavailable".to_string()),
                    });
                }
                (None, None)
            } else {
                let main_bpf =
                    build_exec_seccomp_bpf(deny_network).map_err(SandboxPrepareError::Setup)?;
                let c3_bpf = build_clone3_enosys_bpf().map_err(SandboxPrepareError::Setup)?;
                if main_bpf.len() > u16::MAX as usize || c3_bpf.len() > u16::MAX as usize {
                    return Err(SandboxPrepareError::Setup(
                        "compiled seccomp BPF program exceeds u16::MAX instructions".to_string(),
                    ));
                }
                (Some(main_bpf), Some(c3_bpf))
            }
        } else {
            (None, None)
        };

        let git_ro_bind_mounts = if config.profile == ExecSandboxProfile::WorkspaceWrite
            && !config.allow_git_write
            && probe.capabilities.git_read_only_protected
        {
            collect_git_ro_mounts(&config.workspace_root)?
        } else {
            Vec::new()
        };

        // SAFETY: `geteuid()` and `getegid()` are always safe integer queries.
        let uid = unsafe { libc::geteuid() };
        let gid = unsafe { libc::getegid() };
        let uid_map_line = CString::new(format!("{uid} {uid} 1\n"))
            .map_err(|e| SandboxPrepareError::Setup(e.to_string()))?;
        let gid_map_line = CString::new(format!("{gid} {gid} 1\n"))
            .map_err(|e| SandboxPrepareError::Setup(e.to_string()))?;

        Ok(PreparedSandbox {
            landlock_fd,
            bpf_program,
            clone3_enosys_bpf,
            git_ro_bind_mounts,
            uid_map_line,
            gid_map_line,
            sanitized_env,
        })
    }
}

/// Builds the minimal sanitized environment list for a sandboxed child process.
/// Uses an explicit allowlist of non-secret variables and isolates `HOME`/`TMPDIR`.
pub fn build_sanitized_env(
    scratch_dir: &Path,
    requested_env: &BTreeMap<String, String>,
) -> Vec<(String, String)> {
    let mut env = BTreeMap::new();
    let default_path = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin";
    let sanitized_path = std::env::var("PATH")
        .ok()
        .map(|p| sanitize_path_env(&p))
        .filter(|p| !p.is_empty())
        .unwrap_or_else(|| default_path.to_string());

    env.insert("PATH".to_string(), sanitized_path);
    env.insert("LANG".to_string(), "C.UTF-8".to_string());
    env.insert("LC_ALL".to_string(), "C.UTF-8".to_string());
    let scratch_str = scratch_dir.to_string_lossy().into_owned();
    env.insert("HOME".to_string(), scratch_str.clone());
    env.insert("TMPDIR".to_string(), scratch_str);
    env.insert(
        "GOCACHE".to_string(),
        scratch_dir.join("gocache").to_string_lossy().into_owned(),
    );
    env.insert(
        "GOTMPDIR".to_string(),
        scratch_dir.join("gotmp").to_string_lossy().into_owned(),
    );

    // Preserve safe toolchain environment variables from the host so offline
    // `go test` / `cargo check` can locate read-only toolchains and caches
    // even though `HOME` is isolated to `scratch_dir`.
    for key in [
        "CARGO_HOME",
        "RUSTUP_HOME",
        "GOPATH",
        "GOMODCACHE",
        "GOTOOLCHAIN",
        "GOROOT",
    ] {
        if let Ok(val) = std::env::var(key)
            && !val.is_empty()
            && !val.contains('\0')
        {
            env.insert(key.to_string(), val);
        }
    }

    if let Some(real_home) = std::env::var_os("HOME").map(PathBuf::from) {
        if !env.contains_key("CARGO_HOME") {
            let p = real_home.join(".cargo");
            if p.is_dir() {
                env.insert("CARGO_HOME".to_string(), p.to_string_lossy().into_owned());
            }
        }
        if !env.contains_key("RUSTUP_HOME") {
            let p = real_home.join(".rustup");
            if p.is_dir() {
                env.insert("RUSTUP_HOME".to_string(), p.to_string_lossy().into_owned());
            }
        }
        if !env.contains_key("GOMODCACHE") {
            let p = env
                .get("GOPATH")
                .map(|g| PathBuf::from(g).join("pkg/mod"))
                .unwrap_or_else(|| real_home.join("go/pkg/mod"));
            if p.is_dir() {
                env.insert("GOMODCACHE".to_string(), p.to_string_lossy().into_owned());
            }
        }
    }

    for (k, v) in requested_env {
        if is_allowed_child_env_key(k) && !v.contains('\0') {
            env.insert(k.clone(), v.clone());
        }
    }

    env.into_iter().collect()
}

fn sanitize_path_env(raw: &str) -> String {
    raw.split(':')
        .filter(|seg| !seg.is_empty() && seg.starts_with('/') && !seg.contains('\0'))
        .collect::<Vec<_>>()
        .join(":")
}

fn is_allowed_child_env_key(key: &str) -> bool {
    matches!(
        key,
        "TERM"
            | "COLORTERM"
            | "NO_COLOR"
            | "CLICOLOR"
            | "CLICOLOR_FORCE"
            | "FORCE_COLOR"
            | "TZ"
            | "CI"
            | "CGO_ENABLED"
            | "GOOS"
            | "GOARCH"
            | "GOARM"
            | "GOMAXPROCS"
            | "GOWORK"
            | "RUST_BACKTRACE"
            | "RUST_LOG"
            | "CARGO_TERM_COLOR"
            | "CARGO_INCREMENTAL"
            | "CARGO_HOME"
            | "RUSTUP_HOME"
            | "GOPATH"
            | "GOMODCACHE"
            | "GOTOOLCHAIN"
            | "GOROOT"
            | "MAKEFLAGS"
    )
}

#[cfg(target_os = "linux")]
fn statvfs_preserved_mount_flags(path: &Path) -> libc::c_ulong {
    use std::os::unix::ffi::OsStrExt;
    let Ok(c_path) = CString::new(path.as_os_str().as_bytes()) else {
        return 0;
    };
    let mut vfs = std::mem::MaybeUninit::<libc::statvfs>::uninit();
    // SAFETY: `c_path` is NUL-terminated and `vfs` points to writable `libc::statvfs` storage.
    if unsafe { libc::statvfs(c_path.as_ptr(), vfs.as_mut_ptr()) } != 0 {
        return 0;
    }
    // SAFETY: `statvfs` succeeded and initialized `vfs`.
    let vfs = unsafe { vfs.assume_init() };
    let f = vfs.f_flag;
    let mut flags: libc::c_ulong = 0;
    if (f & libc::ST_NOSUID) != 0 {
        flags |= libc::MS_NOSUID;
    }
    if (f & libc::ST_NODEV) != 0 {
        flags |= libc::MS_NODEV;
    }
    if (f & libc::ST_NOEXEC) != 0 {
        flags |= libc::MS_NOEXEC;
    }
    if (f & libc::ST_NOATIME) != 0 {
        flags |= libc::MS_NOATIME;
    }
    if (f & libc::ST_NODIRATIME) != 0 {
        flags |= libc::MS_NODIRATIME;
    }
    if (f & libc::ST_RELATIME) != 0 {
        flags |= libc::MS_RELATIME;
    }
    flags
}

#[cfg(target_os = "linux")]
fn is_sensitive_read_path(path: &Path, real_home: Option<&Path>) -> bool {
    let canon = std::fs::canonicalize(path).unwrap_or_else(|_| path.to_path_buf());
    if let Some(home) = real_home {
        let canon_home = std::fs::canonicalize(home).unwrap_or_else(|_| home.to_path_buf());
        if canon == canon_home {
            return true;
        }
        for sensitive in [".ssh", ".aws", ".gnupg", ".config/vask"] {
            let s_path = canon_home.join(sensitive);
            if canon == s_path || canon.starts_with(&s_path) {
                return true;
            }
        }
    }
    false
}

#[cfg(target_os = "linux")]
fn collect_toolchain_ro_paths(allow_read_paths: &[PathBuf]) -> Vec<PathBuf> {
    let mut paths = Vec::new();
    let real_home = std::env::var_os("HOME")
        .filter(|v| !v.is_empty())
        .map(PathBuf::from);

    // System Go installation
    paths.push(PathBuf::from("/usr/local/go"));

    // Environment-configured toolchain roots
    for var in ["CARGO_HOME", "RUSTUP_HOME", "GOMODCACHE", "GOROOT"] {
        if let Some(val) = std::env::var_os(var).filter(|v| !v.is_empty()) {
            paths.push(PathBuf::from(val));
        }
    }
    if let Some(gopath) = std::env::var_os("GOPATH").filter(|v| !v.is_empty()) {
        let gp = PathBuf::from(gopath);
        paths.push(gp.join("pkg/mod"));
        paths.push(gp.join("bin"));
    }

    // Standard $HOME toolchain & package cache subdirectories (never $HOME itself)
    if let Some(home) = real_home.as_ref() {
        for rel in [
            ".cargo",
            ".rustup",
            "go/pkg/mod",
            "go/bin",
            ".cache/go-build",
            ".local/bin",
            ".nvm",
            ".volta",
            ".pyenv",
            ".asdf",
            ".local/share/mise",
        ] {
            paths.push(home.join(rel));
        }
    }

    for extra in allow_read_paths {
        paths.push(extra.clone());
    }

    paths
        .into_iter()
        .filter(|p| !is_sensitive_read_path(p, real_home.as_deref()))
        .collect()
}

#[cfg(target_os = "linux")]
fn build_landlock_ruleset_fd(
    kernel_abi: i32,
    workspace_root: &Path,
    scratch_dir: &Path,
    profile: ExecSandboxProfile,
    network_mode: ExecNetworkMode,
    allow_read_paths: &[PathBuf],
) -> Result<OwnedFd, String> {
    use landlock::{
        Access, AccessFs, CompatLevel, Compatible, PathBeneath, PathFd, Ruleset, RulesetAttr,
        RulesetCreatedAttr,
    };

    let abi = landlock_crate_abi(kernel_abi);
    let access_all = AccessFs::from_all(abi);
    let access_dir_ro = AccessFs::from_read(abi);
    let access_file_all = AccessFs::from_file(abi) & !AccessFs::Execute;
    let access_file_ro = AccessFs::from_read(abi) & AccessFs::from_file(abi);

    let mut created = Ruleset::default()
        .set_compatibility(CompatLevel::HardRequirement)
        .handle_access(access_all)
        .map_err(|e| format!("landlock handle_access: {e}"))?
        .create()
        .map_err(|e| format!("landlock create ruleset: {e}"))?;

    let mut seen = HashSet::new();

    // Grant read-only access to required system paths (never $HOME or general /tmp).
    let ro_paths = [
        "/usr",
        "/lib",
        "/lib64",
        "/lib32",
        "/bin",
        "/sbin",
        "/etc/alternatives",
        "/etc/ld.so.cache",
        "/etc/ld.so.conf",
        "/etc/ld.so.conf.d",
        "/etc/ssl",
        "/etc/ca-certificates",
        "/etc/nsswitch.conf",
        "/etc/localtime",
        "/dev/urandom",
        "/dev/random",
        "/dev/zero",
    ];

    for raw in ro_paths {
        created = add_path_rule_if_exists(
            created,
            Path::new(raw),
            access_dir_ro,
            access_file_ro,
            &mut seen,
        )?;
    }

    for tc_path in collect_toolchain_ro_paths(allow_read_paths) {
        created =
            add_path_rule_if_exists(created, &tc_path, access_dir_ro, access_file_ro, &mut seen)?;
    }

    if network_mode != ExecNetworkMode::Deny {
        for raw in ["/etc/resolv.conf", "/etc/hosts"] {
            created = add_path_rule_if_exists(
                created,
                Path::new(raw),
                access_dir_ro,
                access_file_ro,
                &mut seen,
            )?;
        }
    }

    // Allow read/write to /dev/null (common shell redirection target).
    created = add_path_rule_if_exists(
        created,
        Path::new("/dev/null"),
        access_dir_ro,
        access_file_all,
        &mut seen,
    )?;

    // Grant dedicated per-run scratch directory full RW access.
    created = created
        .add_rule(PathBeneath::new(
            PathFd::new(scratch_dir).map_err(|e| format!("open scratch dir: {e}"))?,
            access_all,
        ))
        .map_err(|e| format!("add scratch Landlock rule: {e}"))?;

    // Grant workspaceRoot RO or RW according to profile.
    let ws_access = match profile {
        ExecSandboxProfile::ReadOnly => access_dir_ro,
        ExecSandboxProfile::WorkspaceWrite | ExecSandboxProfile::UnrestrictedHost => access_all,
    };
    created = created
        .add_rule(PathBeneath::new(
            PathFd::new(workspace_root).map_err(|e| format!("open workspaceRoot: {e}"))?,
            ws_access,
        ))
        .map_err(|e| format!("add workspace Landlock rule: {e}"))?;

    let fd: Option<OwnedFd> = created.into();
    fd.ok_or_else(|| "landlock ruleset unexpectedly produced no file descriptor".to_string())
}

#[cfg(target_os = "linux")]
fn add_path_rule_if_exists(
    created: landlock::RulesetCreated,
    path: &Path,
    dir_access: landlock::BitFlags<landlock::AccessFs>,
    file_access: landlock::BitFlags<landlock::AccessFs>,
    seen: &mut HashSet<PathBuf>,
) -> Result<landlock::RulesetCreated, String> {
    use landlock::{PathBeneath, PathFd, RulesetCreatedAttr};

    let Ok(canon) = std::fs::canonicalize(path) else {
        return Ok(created);
    };
    if !seen.insert(canon.clone()) {
        return Ok(created);
    }
    let Ok(meta) = std::fs::metadata(&canon) else {
        return Ok(created);
    };
    let rights = if meta.is_dir() {
        dir_access
    } else {
        file_access
    };
    let fd = PathFd::new(&canon).map_err(|e| format!("PathFd({}): {e}", canon.display()))?;
    created
        .add_rule(PathBeneath::new(fd, rights))
        .map_err(|e| format!("add Landlock rule for {}: {e}", canon.display()))
}

#[cfg(target_os = "linux")]
fn open_git_ro_mount(
    path: &Path,
) -> Result<(std::os::fd::OwnedFd, CString, libc::c_ulong), SandboxPrepareError> {
    use std::os::fd::{AsRawFd, FromRawFd, OwnedFd};
    use std::os::unix::ffi::OsStrExt;

    let flags = statvfs_preserved_mount_flags(path);
    let cstr = CString::new(path.as_os_str().as_bytes())
        .map_err(|_| SandboxPrepareError::Setup("NUL in .git path".to_string()))?;
    // SAFETY: `cstr` is a valid NUL-terminated path; O_PATH | O_NOFOLLOW | O_CLOEXEC
    // pins the exact inode without following symlinks and closes on execve.
    let raw_fd = unsafe {
        libc::open(
            cstr.as_ptr(),
            libc::O_PATH | libc::O_NOFOLLOW | libc::O_CLOEXEC,
        )
    };
    if raw_fd < 0 {
        return Err(SandboxPrepareError::Setup(format!(
            "failed to open .git target {}: {}",
            path.display(),
            io::Error::last_os_error()
        )));
    }
    // SAFETY: `raw_fd` is a newly opened valid file descriptor.
    let owned = unsafe { OwnedFd::from_raw_fd(raw_fd) };
    let proc_fd = CString::new(format!("/proc/self/fd/{}", owned.as_raw_fd()))
        .map_err(|_| SandboxPrepareError::Setup("NUL in proc fd path".to_string()))?;
    Ok((owned, proc_fd, flags))
}

#[cfg(target_os = "linux")]
fn collect_git_ro_mounts(
    workspace_root: &Path,
) -> Result<Vec<(std::os::fd::OwnedFd, CString, libc::c_ulong)>, SandboxPrepareError> {
    let mut mounts = Vec::new();
    let mut seen = HashSet::new();
    let mut stack = vec![workspace_root.to_path_buf()];
    const MAX_DIRS_TO_SCAN: usize = 8192;
    let mut scanned = 0usize;

    while let Some(dir) = stack.pop() {
        scanned += 1;
        if scanned > MAX_DIRS_TO_SCAN {
            break;
        }
        let Ok(rd) = std::fs::read_dir(&dir) else {
            continue;
        };
        for entry in rd.flatten() {
            let name = entry.file_name();
            let path = entry.path();
            let Ok(meta) = std::fs::symlink_metadata(&path) else {
                continue;
            };
            if meta.file_type().is_symlink() {
                if name == ".git" {
                    return Err(SandboxPrepareError::Setup(
                        "refusing .git RO bind mount over symlink".to_string(),
                    ));
                }
                continue;
            }
            if name == ".git" {
                if seen.insert(path.clone()) {
                    mounts.push(open_git_ro_mount(&path)?);
                }
                // If .git is a gitfile (`gitdir: ...`) pointing inside workspace_root, protect that target too.
                if meta.is_file()
                    && let Ok(text) = std::fs::read_to_string(&path)
                    && let Some(raw_gitdir) = text
                        .lines()
                        .find_map(|l| l.trim().strip_prefix("gitdir:"))
                        .map(str::trim)
                    && !raw_gitdir.is_empty()
                {
                    let cand = if Path::new(raw_gitdir).is_absolute() {
                        PathBuf::from(raw_gitdir)
                    } else {
                        dir.join(raw_gitdir)
                    };
                    if let Ok(canon_gitdir) = std::fs::canonicalize(&cand)
                        && canon_gitdir.starts_with(workspace_root)
                        && seen.insert(canon_gitdir.clone())
                    {
                        mounts.push(open_git_ro_mount(&canon_gitdir)?);
                    }
                }
                continue;
            }
            if meta.is_dir() {
                stack.push(path);
            }
        }
    }

    Ok(mounts)
}

#[cfg(target_os = "linux")]
unsafe fn apply_git_ro_bind_mounts(
    mounts: &[(std::os::fd::OwnedFd, CString, libc::c_ulong)],
    uid_map_line: &CString,
    gid_map_line: &CString,
) -> io::Result<()> {
    // SAFETY: All calls here are raw syscalls in the child between fork() and execve().
    unsafe {
        if libc::unshare(libc::CLONE_NEWUSER | libc::CLONE_NEWNS) != 0 {
            return Err(io::Error::last_os_error());
        }

        write_proc_file_raw(c"/proc/self/setgroups".as_ptr(), b"deny\n")?;
        write_proc_file_raw(c"/proc/self/uid_map".as_ptr(), uid_map_line.as_bytes())?;
        write_proc_file_raw(c"/proc/self/gid_map".as_ptr(), gid_map_line.as_bytes())?;

        // Ensure mount propagation is private so remount does not leak.
        let _ = libc::mount(
            c"".as_ptr(),
            c"/".as_ptr(),
            std::ptr::null(),
            libc::MS_REC | libc::MS_PRIVATE,
            std::ptr::null(),
        );

        for (_fd, git_cstr, preserved_flags) in mounts {
            if libc::mount(
                git_cstr.as_ptr(),
                git_cstr.as_ptr(),
                std::ptr::null(),
                libc::MS_BIND | libc::MS_REC,
                std::ptr::null(),
            ) != 0
            {
                return Err(io::Error::last_os_error());
            }

            if libc::mount(
                std::ptr::null(),
                git_cstr.as_ptr(),
                std::ptr::null(),
                libc::MS_BIND
                    | libc::MS_REMOUNT
                    | libc::MS_RDONLY
                    | libc::MS_REC
                    | *preserved_flags,
                std::ptr::null(),
            ) != 0
            {
                return Err(io::Error::last_os_error());
            }
        }
    }
    Ok(())
}

#[cfg(target_os = "linux")]
unsafe fn write_proc_file_raw(path: *const libc::c_char, data: &[u8]) -> io::Result<()> {
    // SAFETY: `open`, `write`, and `close` are async-signal-safe syscalls. Zero heap allocation.
    unsafe {
        let fd = libc::open(path, libc::O_WRONLY | libc::O_CLOEXEC);
        if fd < 0 {
            return Err(io::Error::last_os_error());
        }
        let written = libc::write(fd, data.as_ptr().cast::<libc::c_void>(), data.len());
        let saved_err = if written < 0 {
            Some(io::Error::last_os_error())
        } else if (written as usize) != data.len() {
            Some(io::Error::from_raw_os_error(libc::EIO))
        } else {
            None
        };
        libc::close(fd);
        if let Some(err) = saved_err {
            return Err(err);
        }
    }
    Ok(())
}

#[cfg(target_os = "linux")]
fn probe_user_mount_namespace() -> bool {
    use std::os::unix::fs::DirBuilderExt;

    let mut probe_dir = None;
    for _ in 0..8 {
        let seq = PROBE_SEQ.fetch_add(1, Ordering::Relaxed);
        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|d| d.as_nanos())
            .unwrap_or(0);
        let candidate = std::env::temp_dir().join(format!(
            "vask-ns-probe-{}-{seq}-{nanos}",
            std::process::id()
        ));
        if std::fs::DirBuilder::new()
            .mode(0o700)
            .create(&candidate)
            .is_ok()
        {
            probe_dir = Some(candidate);
            break;
        }
    }
    let Some(probe_dir) = probe_dir else {
        return false;
    };

    // SAFETY: `geteuid()`/`getegid()` are safe integer queries.
    let uid = unsafe { libc::geteuid() };
    let gid = unsafe { libc::getegid() };
    let Ok(uid_line) = CString::new(format!("{uid} {uid} 1\n")) else {
        let _ = std::fs::remove_dir_all(&probe_dir);
        return false;
    };
    let Ok(gid_line) = CString::new(format!("{gid} {gid} 1\n")) else {
        let _ = std::fs::remove_dir_all(&probe_dir);
        return false;
    };

    let Ok(probe_mount) = open_git_ro_mount(&probe_dir) else {
        let _ = std::fs::remove_dir_all(&probe_dir);
        return false;
    };
    let probe_mounts = [probe_mount];
    // SAFETY: `fork()` in a probe child that performs only raw syscalls and `_exit`.
    let pid = unsafe { libc::fork() };
    if pid < 0 {
        let _ = std::fs::remove_dir_all(&probe_dir);
        return false;
    }
    if pid == 0 {
        // SAFETY: Child performs only raw syscalls then `_exit`.
        let ok = unsafe { apply_git_ro_bind_mounts(&probe_mounts, &uid_line, &gid_line).is_ok() };
        unsafe {
            libc::_exit(if ok { 0 } else { 1 });
        }
    }

    let mut status: libc::c_int = 0;
    // SAFETY: Reaps the probe child PID just spawned above.
    let waited = unsafe { libc::waitpid(pid, std::ptr::addr_of_mut!(status), 0) };
    let _ = std::fs::remove_dir_all(&probe_dir);
    waited == pid && libc::WIFEXITED(status) && libc::WEXITSTATUS(status) == 0
}

#[cfg(target_os = "linux")]
fn probe_landlock_abi() -> (i32, Option<String>) {
    const LANDLOCK_CREATE_RULESET_VERSION: u32 = 1 << 0;

    // SAFETY: Calling `SYS_landlock_create_ruleset` with `attr = NULL`, `size = 0`, and
    // `flags = LANDLOCK_CREATE_RULESET_VERSION` is a read-only kernel ABI query defined by
    // Linux's Landlock UAPI; the kernel does not dereference `attr` when `VERSION` is set.
    let rc = unsafe {
        libc::syscall(
            libc::SYS_landlock_create_ruleset,
            std::ptr::null::<libc::c_void>(),
            0usize,
            LANDLOCK_CREATE_RULESET_VERSION,
        )
    };

    if rc >= 1 {
        let abi = i32::try_from(rc).unwrap_or(i32::MAX);
        let _crate_abi = landlock_crate_abi(abi);
        (abi, None)
    } else {
        let err = std::io::Error::last_os_error();
        let reason = match err.raw_os_error() {
            Some(libc::ENOSYS) => "landlock_create_ruleset returned ENOSYS".to_string(),
            Some(libc::EOPNOTSUPP) => "landlock_create_ruleset returned EOPNOTSUPP".to_string(),
            _ => format!("landlock_create_ruleset failed: {err}"),
        };
        (0, Some(reason))
    }
}

#[cfg(target_os = "linux")]
fn landlock_crate_abi(kernel_abi: i32) -> landlock::ABI {
    match kernel_abi {
        1 => landlock::ABI::V1,
        2 => landlock::ABI::V2,
        3 => landlock::ABI::V3,
        4 => landlock::ABI::V4,
        _ => landlock::ABI::V5,
    }
}

#[cfg(target_os = "linux")]
fn probe_seccomp_bpf() -> (bool, Option<String>) {
    const SECCOMP_GET_ACTION_AVAIL: libc::c_ulong = 2;
    const SECCOMP_RET_ERRNO_BASE: u32 = 0x0005_0000;

    // SAFETY: `prctl(PR_GET_SECCOMP)` takes no pointers and queries whether seccomp is enabled
    // in the kernel (returns 0 if disabled on this process, or -1/EINVAL if compiled out).
    let prctl_rc = unsafe { libc::prctl(libc::PR_GET_SECCOMP, 0, 0, 0, 0) };
    if prctl_rc < 0 {
        let err = std::io::Error::last_os_error();
        return (false, Some(format!("PR_GET_SECCOMP failed: {err}")));
    }

    let mut action: u32 = SECCOMP_RET_ERRNO_BASE;
    // SAFETY: `SYS_seccomp(SECCOMP_GET_ACTION_AVAIL, 0, &mut action)` reads a single valid `u32`
    // stack pointer and does not install any filter onto the calling thread.
    let seccomp_rc = unsafe {
        libc::syscall(
            libc::SYS_seccomp,
            SECCOMP_GET_ACTION_AVAIL,
            0usize,
            std::ptr::addr_of_mut!(action),
        )
    };
    if seccomp_rc != 0 {
        let err = std::io::Error::last_os_error();
        return (
            false,
            Some(format!("seccomp(SECCOMP_GET_ACTION_AVAIL) failed: {err}")),
        );
    }

    if let Err(err) = build_exec_seccomp_bpf(true) {
        return (
            false,
            Some(format!("seccompiler BPF compile failed: {err}")),
        );
    }
    if let Err(err) = build_clone3_enosys_bpf() {
        return (
            false,
            Some(format!("seccompiler clone3 BPF compile failed: {err}")),
        );
    }

    (true, None)
}

/// Compiles the `seccomp-bpf` filter used by `exec.run` children.
/// Blocks all non-Unix socket creation with `EPERM` when `deny_network` is true, and blocks
/// privilege, mount, namespace, and kernel observability/keyring syscalls with `EPERM`.
#[cfg(target_os = "linux")]
pub fn build_exec_seccomp_bpf(deny_network: bool) -> Result<seccompiler::BpfProgram, String> {
    use seccompiler::{
        BpfProgram, SeccompAction, SeccompCmpArgLen, SeccompCmpOp, SeccompCondition, SeccompFilter,
        SeccompRule,
    };

    let arch = host_target_arch()?;
    let mut rules: BTreeMap<i64, Vec<SeccompRule>> = BTreeMap::new();

    if deny_network {
        // Allowlist AF_UNIX only; reject AF_INET, AF_INET6, AF_NETLINK, AF_PACKET, etc. with EPERM.
        let non_unix_rule = vec![
            SeccompRule::new(vec![
                SeccompCondition::new(
                    0,
                    SeccompCmpArgLen::Dword,
                    SeccompCmpOp::Ne,
                    libc::AF_UNIX as u64,
                )
                .map_err(|e| e.to_string())?,
            ])
            .map_err(|e| e.to_string())?,
        ];
        rules.insert(libc::SYS_socket, non_unix_rule.clone());
        rules.insert(libc::SYS_socketpair, non_unix_rule);
    }

    // Block privilege escalation, mount/namespace manipulation, kernel/observability/keyring syscalls.
    let blocked_syscalls = [
        libc::SYS_ptrace,
        libc::SYS_process_vm_readv,
        libc::SYS_process_vm_writev,
        libc::SYS_kexec_load,
        libc::SYS_kexec_file_load,
        libc::SYS_init_module,
        libc::SYS_finit_module,
        libc::SYS_delete_module,
        libc::SYS_reboot,
        libc::SYS_swapon,
        libc::SYS_swapoff,
        libc::SYS_setuid,
        libc::SYS_setgid,
        libc::SYS_setresuid,
        libc::SYS_setresgid,
        libc::SYS_setreuid,
        libc::SYS_setregid,
        libc::SYS_capset,
        libc::SYS_mount,
        libc::SYS_umount2,
        libc::SYS_fsopen,
        libc::SYS_fsconfig,
        libc::SYS_fsmount,
        libc::SYS_move_mount,
        libc::SYS_open_tree,
        libc::SYS_fspick,
        libc::SYS_pivot_root,
        libc::SYS_chroot,
        libc::SYS_unshare,
        libc::SYS_setns,
        libc::SYS_userfaultfd,
        libc::SYS_io_uring_setup,
        libc::SYS_io_uring_enter,
        libc::SYS_io_uring_register,
        libc::SYS_bpf,
        libc::SYS_perf_event_open,
        libc::SYS_keyctl,
        libc::SYS_add_key,
        libc::SYS_request_key,
    ];
    for nr in blocked_syscalls {
        rules.insert(nr, vec![]);
    }

    // Block clone(2) when creating new namespaces.
    const CLONE_NEWTIME_BIT: u64 = 0x0000_0080;
    let ns_flags = [
        libc::CLONE_NEWNS as u64,
        libc::CLONE_NEWUTS as u64,
        libc::CLONE_NEWIPC as u64,
        libc::CLONE_NEWUSER as u64,
        libc::CLONE_NEWPID as u64,
        libc::CLONE_NEWNET as u64,
        libc::CLONE_NEWCGROUP as u64,
        CLONE_NEWTIME_BIT,
    ];
    let mut clone_rules = Vec::with_capacity(ns_flags.len());
    for flag in ns_flags {
        clone_rules.push(
            SeccompRule::new(vec![
                SeccompCondition::new(
                    0,
                    SeccompCmpArgLen::Qword,
                    SeccompCmpOp::MaskedEq(flag),
                    flag,
                )
                .map_err(|e| e.to_string())?,
            ])
            .map_err(|e| e.to_string())?,
        );
    }
    rules.insert(libc::SYS_clone, clone_rules);

    let filter = SeccompFilter::new(
        rules,
        SeccompAction::Allow,
        SeccompAction::Errno(libc::EPERM as u32),
        arch,
    )
    .map_err(|e| e.to_string())?;

    BpfProgram::try_from(filter).map_err(|e| e.to_string())
}

/// Returns ENOSYS for `clone3(2)` so glibc `pthread_create` falls back cleanly to `clone(2)`
/// (whose namespace flags are inspected by `build_exec_seccomp_bpf`), closing the pointer-based
/// `clone3` namespace bypass.
#[cfg(target_os = "linux")]
fn build_clone3_enosys_bpf() -> Result<seccompiler::BpfProgram, String> {
    use seccompiler::{BpfProgram, SeccompAction, SeccompFilter, SeccompRule};

    let arch = host_target_arch()?;
    let mut rules: BTreeMap<i64, Vec<SeccompRule>> = BTreeMap::new();
    rules.insert(libc::SYS_clone3, vec![]);

    let filter = SeccompFilter::new(
        rules,
        SeccompAction::Allow,
        SeccompAction::Errno(libc::ENOSYS as u32),
        arch,
    )
    .map_err(|e| e.to_string())?;

    BpfProgram::try_from(filter).map_err(|e| e.to_string())
}

/// Compiles a baseline deny-egress seccomp-bpf program to verify architecture support.
#[cfg(target_os = "linux")]
pub fn build_test_deny_egress_bpf() -> Result<seccompiler::BpfProgram, String> {
    build_exec_seccomp_bpf(true)
}

#[cfg(target_os = "linux")]
fn host_target_arch() -> Result<seccompiler::TargetArch, String> {
    match std::env::consts::ARCH {
        "x86_64" => Ok(seccompiler::TargetArch::x86_64),
        "aarch64" => Ok(seccompiler::TargetArch::aarch64),
        other => Err(format!("unsupported seccomp arch: {other}")),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn probe_reports_kernel_landlock_and_seccomp() {
        let probe = probe_sandbox();
        assert!(
            probe.capabilities.landlock_abi >= 1,
            "expected Landlock ABI >= 1 on WSL2 kernel, got {:?} ({:?})",
            probe.capabilities,
            probe.degraded_reason
        );
        assert!(
            probe.capabilities.seccomp,
            "expected seccomp-bpf to be available, got {:?}",
            probe.degraded_reason
        );
        assert!(probe.is_fully_available());
        assert!(probe.degraded_reason.is_none());
        assert!(!probe.capabilities.net_namespace);
    }

    #[test]
    fn seccompiler_builds_egress_bpf_program() {
        let prog = build_test_deny_egress_bpf().expect("compile BPF");
        assert!(!prog.is_empty());
    }

    #[test]
    fn sanitized_env_uses_strict_allowlist_and_isolates_home() {
        let mut req = BTreeMap::new();
        req.insert("GEMINI_API_KEY".to_string(), "secret".to_string());
        req.insert("AWS_SECRET_ACCESS_KEY".to_string(), "secret2".to_string());
        req.insert("VASK_VAULT_PASSPHRASE".to_string(), "secret3".to_string());
        req.insert("LD_PRELOAD".to_string(), "/evil.so".to_string());
        req.insert("LD_DEBUG".to_string(), "all".to_string());
        req.insert("PYTHONPATH".to_string(), "/evil/py".to_string());
        req.insert("NODE_OPTIONS".to_string(), "--require /evil.js".to_string());
        req.insert("GIT_SSH_COMMAND".to_string(), "evil".to_string());
        req.insert("HOME".to_string(), "/real/home".to_string());
        req.insert("CGO_ENABLED".to_string(), "0".to_string());
        req.insert("TERM".to_string(), "dumb".to_string());

        let scratch = Path::new("/tmp/vask-scratch-test");
        let out: BTreeMap<String, String> =
            build_sanitized_env(scratch, &req).into_iter().collect();
        assert_eq!(
            out.get("HOME").map(String::as_str),
            Some("/tmp/vask-scratch-test")
        );
        assert_eq!(
            out.get("TMPDIR").map(String::as_str),
            Some("/tmp/vask-scratch-test")
        );
        assert_eq!(out.get("CGO_ENABLED").map(String::as_str), Some("0"));
        assert_eq!(out.get("TERM").map(String::as_str), Some("dumb"));
        for blocked in [
            "GEMINI_API_KEY",
            "AWS_SECRET_ACCESS_KEY",
            "VASK_VAULT_PASSPHRASE",
            "LD_PRELOAD",
            "LD_DEBUG",
            "PYTHONPATH",
            "NODE_OPTIONS",
            "GIT_SSH_COMMAND",
        ] {
            assert!(!out.contains_key(blocked), "{blocked} must be stripped");
        }
    }
}
