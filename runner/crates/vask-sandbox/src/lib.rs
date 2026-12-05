use std::collections::BTreeMap;

/// Runtime sandbox capability detection result returned by [`probe_sandbox`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SandboxCapabilities {
    /// Highest Landlock ABI version supported by the running kernel (0 if unavailable).
    pub landlock_abi: i32,
    /// True if kernel seccomp-bpf filtering is available and BPF compilation succeeds.
    pub seccomp: bool,
    /// True if unprivileged user/network namespace isolation is enabled (deferred to v0.2).
    pub net_namespace: bool,
    /// True if Landlock can enforce read-only `.git` protection.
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

/// Probes host kernel support for Linux Landlock and seccomp-bpf without mutating
/// the long-lived `vask-runner` process state.
pub fn probe_sandbox() -> SandboxProbe {
    #[cfg(target_os = "linux")]
    {
        let (landlock_abi, landlock_err) = probe_landlock_abi();
        let (seccomp, seccomp_err) = probe_seccomp_bpf();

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
                git_read_only_protected: landlock_abi > 0,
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
        // Also ensure the `landlock` crate recognizes a valid ABI mapping.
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

    // Verify pure-Rust seccompiler BPF generation works for the host architecture.
    if let Err(err) = build_test_deny_egress_bpf() {
        return (
            false,
            Some(format!("seccompiler BPF compile failed: {err}")),
        );
    }

    (true, None)
}

/// Compiles a baseline seccomp-bpf program using pure-Rust `seccompiler` to verify
/// architecture support without installing it on the parent runner process.
#[cfg(target_os = "linux")]
pub fn build_test_deny_egress_bpf() -> Result<seccompiler::BpfProgram, String> {
    let arch = host_target_arch()?;
    let mut rules: BTreeMap<i64, Vec<seccompiler::SeccompRule>> = BTreeMap::new();
    // Block AF_INET (2) and AF_INET6 (10) socket creation with EACCES.
    let deny_inet = seccompiler::SeccompRule::new(vec![
        seccompiler::SeccompCondition::new(
            0,
            seccompiler::SeccompCmpArgLen::Dword,
            seccompiler::SeccompCmpOp::Eq,
            libc::AF_INET as u64,
        )
        .map_err(|e| e.to_string())?,
    ])
    .map_err(|e| e.to_string())?;
    let deny_inet6 = seccompiler::SeccompRule::new(vec![
        seccompiler::SeccompCondition::new(
            0,
            seccompiler::SeccompCmpArgLen::Dword,
            seccompiler::SeccompCmpOp::Eq,
            libc::AF_INET6 as u64,
        )
        .map_err(|e| e.to_string())?,
    ])
    .map_err(|e| e.to_string())?;
    rules.insert(libc::SYS_socket, vec![deny_inet, deny_inet6]);

    let filter = seccompiler::SeccompFilter::new(
        rules,
        seccompiler::SeccompAction::Allow,
        seccompiler::SeccompAction::Errno(libc::EACCES as u32),
        arch,
    )
    .map_err(|e| e.to_string())?;

    seccompiler::BpfProgram::try_from(filter).map_err(|e| e.to_string())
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
        assert!(probe.capabilities.git_read_only_protected);
    }

    #[test]
    fn seccompiler_builds_egress_bpf_program() {
        let prog = build_test_deny_egress_bpf().expect("compile BPF");
        assert!(!prog.is_empty());
    }
}
