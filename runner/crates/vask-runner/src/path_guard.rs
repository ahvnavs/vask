//! Workspace path containment, symlink escape prevention, `.git` write protection,
//! and Linux `openat2(RESOLVE_BENEATH)` helpers.

use crate::ipc::{CODE_SANDBOX_PATH_DENIED, ERR_NAME_SANDBOX_PATH_DENIED, RpcError};
use serde_json::json;
use std::ffi::{CString, OsStr};
use std::fs::{self, File};
use std::io;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd};
use std::os::unix::ffi::OsStrExt;
use std::path::{Component, Path, PathBuf};

/// Canonicalized workspace root handle with an open directory FD for `openat2(RESOLVE_BENEATH)`.
#[derive(Debug)]
pub struct WorkspaceRoot {
    canonical: PathBuf,
    dir_fd: OwnedFd,
}

#[derive(Debug, Clone)]
pub struct ResolvedPath {
    pub rel: PathBuf,
    pub rel_display: String,
    pub canonical_abs: PathBuf,
}

impl WorkspaceRoot {
    /// Opens and canonicalizes `root`, rejecting non-existent or non-directory roots.
    pub fn open(root: &Path) -> Result<Self, io::Error> {
        let canonical = fs::canonicalize(root)?;
        let meta = fs::metadata(&canonical)?;
        if !meta.is_dir() {
            return Err(io::Error::new(
                io::ErrorKind::NotADirectory,
                "workspaceRoot is not a directory",
            ));
        }
        let dir_fd = open_dir_fd(&canonical)?;
        Ok(Self { canonical, dir_fd })
    }

    pub fn path(&self) -> &Path {
        &self.canonical
    }

    /// Validates a workspace-relative path syntactically without resolving symlinks yet.
    pub fn normalize_relative(&self, raw: &str, allow_empty: bool) -> Result<PathBuf, RpcError> {
        if raw.contains('\0') {
            return Err(path_denied(raw, "path contains NUL byte"));
        }
        if Path::new(raw).is_absolute() {
            return Err(path_denied(raw, "absolute paths are not permitted"));
        }
        if raw.is_empty() {
            if allow_empty {
                return Ok(PathBuf::from("."));
            }
            return Err(path_denied(raw, "path must not be empty"));
        }

        let mut normalized = PathBuf::new();
        for comp in Path::new(raw).components() {
            match comp {
                Component::CurDir => {}
                Component::Normal(seg) => normalized.push(seg),
                Component::ParentDir | Component::RootDir | Component::Prefix(_) => {
                    return Err(path_denied(
                        raw,
                        "path traversal outside workspaceRoot denied",
                    ));
                }
            }
        }

        if normalized.as_os_str().is_empty() {
            if allow_empty {
                return Ok(PathBuf::from("."));
            }
            return Err(path_denied(raw, "path must reference a file or directory"));
        }
        Ok(normalized)
    }

    /// Resolves an existing path inside `workspaceRoot`, rejecting symlink escapes outside root.
    pub fn resolve_existing(&self, raw: &str, allow_empty: bool) -> Result<ResolvedPath, RpcError> {
        let rel = self.normalize_relative(raw, allow_empty)?;
        let joined = if rel == Path::new(".") {
            self.canonical.clone()
        } else {
            self.canonical.join(&rel)
        };

        // Check prefix symlinks before canonicalize so dangling external symlinks fail with
        // ERR_SANDBOX_PATH_DENIED rather than generic NotFound.
        self.check_existing_prefixes(&rel, raw, true)?;

        let canonical_abs = match fs::canonicalize(&joined) {
            Ok(p) => p,
            Err(err) if err.kind() == io::ErrorKind::NotFound => {
                return Err(err_not_found(raw));
            }
            Err(err) => {
                return Err(path_denied(raw, format!("cannot resolve path: {err}")));
            }
        };

        if !canonical_abs.starts_with(&self.canonical) {
            return Err(path_denied(raw, "symlink escapes workspaceRoot"));
        }

        let canonical_rel = canonical_abs
            .strip_prefix(&self.canonical)
            .map_err(|_| path_denied(raw, "path escapes workspaceRoot"))?;

        let rel_display = if canonical_rel.as_os_str().is_empty() {
            ".".to_string()
        } else {
            path_to_slash(canonical_rel)
        };

        Ok(ResolvedPath {
            rel: if canonical_rel.as_os_str().is_empty() {
                PathBuf::from(".")
            } else {
                canonical_rel.to_path_buf()
            },
            rel_display,
            canonical_abs,
        })
    }

    /// Resolves a target path for read/write mutations (`fs.patch`).
    /// Rejects traversal, external symlinks (including dangling ones), and any `.git` target.
    pub fn resolve_write_target(&self, raw: &str) -> Result<ResolvedPath, RpcError> {
        let rel = self.normalize_relative(raw, false)?;
        if is_git_rel_path(&rel) {
            return Err(path_denied(raw, "read-only .git write denied"));
        }

        // Walk every component from canonical root, rejecting symlinks that escape or point to .git.
        let mut cur = self.canonical.clone();
        let mut remaining_start = None;
        let comps: Vec<&OsStr> = rel.iter().collect();

        for (idx, seg) in comps.iter().enumerate() {
            cur.push(seg);
            match fs::symlink_metadata(&cur) {
                Ok(meta) => {
                    if meta.file_type().is_symlink() {
                        let resolved = fs::canonicalize(&cur).map_err(|_| {
                            path_denied(raw, "dangling or escaping symlink in target path")
                        })?;
                        if !resolved.starts_with(&self.canonical) {
                            return Err(path_denied(raw, "symlink escapes workspaceRoot"));
                        }
                        let canon_rel = resolved
                            .strip_prefix(&self.canonical)
                            .map_err(|_| path_denied(raw, "symlink escapes workspaceRoot"))?;
                        if is_git_rel_path(canon_rel) {
                            return Err(path_denied(
                                raw,
                                "read-only .git write denied via symlink",
                            ));
                        }
                        cur = resolved;
                    }
                }
                Err(err) if err.kind() == io::ErrorKind::NotFound => {
                    remaining_start = Some(idx);
                    break;
                }
                Err(err) => {
                    return Err(path_denied(raw, format!("cannot inspect path: {err}")));
                }
            }
        }

        let canonical_abs = if let Some(start) = remaining_start {
            // cur already includes comps[start], which does not exist; strip it to get deepest existing ancestor.
            cur.pop();
            let ancestor = fs::canonicalize(&cur)
                .map_err(|e| path_denied(raw, format!("cannot canonicalize parent: {e}")))?;
            if !ancestor.starts_with(&self.canonical) {
                return Err(path_denied(raw, "parent path escapes workspaceRoot"));
            }
            let mut full = ancestor;
            for seg in &comps[start..] {
                full.push(seg);
            }
            full
        } else {
            let resolved = fs::canonicalize(&cur)
                .map_err(|e| path_denied(raw, format!("cannot canonicalize path: {e}")))?;
            if !resolved.starts_with(&self.canonical) {
                return Err(path_denied(raw, "target escapes workspaceRoot"));
            }
            resolved
        };

        let canonical_rel = canonical_abs
            .strip_prefix(&self.canonical)
            .map_err(|_| path_denied(raw, "target escapes workspaceRoot"))?;
        if is_git_rel_path(canonical_rel) {
            return Err(path_denied(raw, "read-only .git write denied"));
        }

        Ok(ResolvedPath {
            rel: canonical_rel.to_path_buf(),
            rel_display: path_to_slash(canonical_rel),
            canonical_abs,
        })
    }

    fn check_existing_prefixes(
        &self,
        rel: &Path,
        raw: &str,
        allow_git_read: bool,
    ) -> Result<(), RpcError> {
        if rel == Path::new(".") {
            return Ok(());
        }
        let mut cur = self.canonical.clone();
        for seg in rel.iter() {
            cur.push(seg);
            match fs::symlink_metadata(&cur) {
                Ok(meta) => {
                    if meta.file_type().is_symlink() {
                        let resolved = fs::canonicalize(&cur)
                            .map_err(|_| path_denied(raw, "dangling or escaping symlink"))?;
                        if !resolved.starts_with(&self.canonical) {
                            return Err(path_denied(raw, "symlink escapes workspaceRoot"));
                        }
                        if !allow_git_read
                            && let Ok(canon_rel) = resolved.strip_prefix(&self.canonical)
                            && is_git_rel_path(canon_rel)
                        {
                            return Err(path_denied(raw, "read-only .git write denied"));
                        }
                        cur = resolved;
                    }
                }
                Err(err) if err.kind() == io::ErrorKind::NotFound => {
                    return Ok(());
                }
                Err(err) => {
                    return Err(path_denied(raw, format!("cannot inspect path: {err}")));
                }
            }
        }
        Ok(())
    }

    /// Stats an existing relative path inside `workspaceRoot` via `openat2(RESOLVE_BENEATH)`
    /// with `O_PATH | O_CLOEXEC` (never opening special files or devices).
    pub fn stat_beneath(&self, rel: &Path, raw_for_err: &str) -> Result<libc::stat, RpcError> {
        let fd_owned: Option<OwnedFd> = if rel == Path::new(".") || rel.as_os_str().is_empty() {
            None
        } else {
            let flags = libc::O_PATH | libc::O_CLOEXEC;
            let fd = match openat2_beneath(&self.dir_fd, rel, flags, 0) {
                Ok(fd) => fd,
                Err(err) if is_escape_errno(&err) => {
                    return Err(path_denied(
                        raw_for_err,
                        format!("openat2 blocked path: {err}"),
                    ));
                }
                Err(err) if err.kind() == io::ErrorKind::NotFound => {
                    return Err(err_not_found(raw_for_err));
                }
                Err(err) if err.raw_os_error() == Some(libc::ENOSYS) => {
                    open_beneath_nofollow(&self.dir_fd, rel, flags, 0).map_err(|e| {
                        if is_escape_errno(&e) {
                            path_denied(raw_for_err, format!("symlink traversal denied: {e}"))
                        } else if e.kind() == io::ErrorKind::NotFound {
                            err_not_found(raw_for_err)
                        } else {
                            err_not_found_or_io(raw_for_err, e)
                        }
                    })?
                }
                Err(err) => {
                    return Err(RpcError::new(
                        crate::ipc::CODE_INVALID_PARAMS,
                        format!("cannot stat {raw_for_err}: {err}"),
                    ));
                }
            };
            Some(fd)
        };

        let raw_fd = fd_owned
            .as_ref()
            .map_or(self.dir_fd.as_raw_fd(), |f| f.as_raw_fd());
        let mut st = std::mem::MaybeUninit::<libc::stat>::uninit();
        // SAFETY: `raw_fd` is a valid open fd (or `O_PATH` fd) and `st` is writable `libc::stat`.
        let rc = unsafe { libc::fstat(raw_fd, st.as_mut_ptr()) };
        if rc < 0 {
            return Err(RpcError::new(
                crate::ipc::CODE_INVALID_PARAMS,
                format!("cannot stat {raw_for_err}: {}", io::Error::last_os_error()),
            ));
        }
        // SAFETY: `fstat` succeeded and initialized `st`.
        Ok(unsafe { st.assume_init() })
    }

    /// Opens an existing relative path inside `workspaceRoot` using Linux `openat2(RESOLVE_BENEATH)`
    /// (falling back to `O_NOFOLLOW` if `openat2` returns `ENOSYS`).
    pub fn open_read_beneath(&self, rel: &Path, raw_for_err: &str) -> Result<File, RpcError> {
        let flags = libc::O_RDONLY | libc::O_CLOEXEC | libc::O_NONBLOCK;
        match openat2_beneath(&self.dir_fd, rel, flags, 0) {
            Ok(fd) => Ok(File::from(fd)),
            Err(err) if is_escape_errno(&err) => Err(path_denied(
                raw_for_err,
                format!("openat2 blocked path: {err}"),
            )),
            Err(err) if err.kind() == io::ErrorKind::NotFound => Err(err_not_found(raw_for_err)),
            Err(err) if err.raw_os_error() == Some(libc::ENOSYS) => {
                // Fallback for kernels without openat2: component-wise openat with O_NOFOLLOW.
                open_beneath_nofollow(&self.dir_fd, rel, flags, 0)
                    .map(File::from)
                    .map_err(|e| {
                        if is_escape_errno(&e) {
                            path_denied(raw_for_err, format!("symlink traversal denied: {e}"))
                        } else if e.kind() == io::ErrorKind::NotFound {
                            err_not_found(raw_for_err)
                        } else {
                            err_not_found_or_io(raw_for_err, e)
                        }
                    })
            }
            Err(err) => Err(RpcError::new(
                crate::ipc::CODE_INVALID_PARAMS,
                format!("cannot open {raw_for_err}: {err}"),
            )),
        }
    }

    /// Opens an existing directory beneath `workspaceRoot` using `openat2(RESOLVE_BENEATH)`
    /// (falling back to `O_NOFOLLOW` if `openat2` returns `ENOSYS`).
    pub fn open_dir_beneath(&self, rel: &Path, raw_for_err: &str) -> Result<OwnedFd, RpcError> {
        if rel == Path::new(".") || rel.as_os_str().is_empty() {
            return open_fresh_dir_dot(&self.dir_fd)
                .map_err(|e| path_denied(raw_for_err, format!("reopen workspace fd: {e}")));
        }
        let flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC;
        match openat2_beneath(&self.dir_fd, rel, flags, 0) {
            Ok(fd) => Ok(fd),
            Err(err) if is_escape_errno(&err) => Err(path_denied(
                raw_for_err,
                format!("openat2 blocked path: {err}"),
            )),
            Err(err) if err.kind() == io::ErrorKind::NotFound => Err(err_not_found(raw_for_err)),
            Err(err) if err.raw_os_error() == Some(libc::ENOTDIR) => Err(RpcError::new(
                crate::ipc::CODE_INVALID_PARAMS,
                format!("Invalid params: {raw_for_err} is not a directory"),
            )),
            Err(err) if err.raw_os_error() == Some(libc::ENOSYS) => {
                open_beneath_nofollow(&self.dir_fd, rel, flags, 0).map_err(|e| {
                    if is_escape_errno(&e) {
                        path_denied(raw_for_err, format!("symlink traversal denied: {e}"))
                    } else if e.kind() == io::ErrorKind::NotFound {
                        err_not_found(raw_for_err)
                    } else if e.raw_os_error() == Some(libc::ENOTDIR) {
                        RpcError::new(
                            crate::ipc::CODE_INVALID_PARAMS,
                            format!("Invalid params: {raw_for_err} is not a directory"),
                        )
                    } else {
                        err_not_found_or_io(raw_for_err, e)
                    }
                })
            }
            Err(err) => Err(RpcError::new(
                crate::ipc::CODE_INVALID_PARAMS,
                format!("cannot open directory {raw_for_err}: {err}"),
            )),
        }
    }

    /// Opens an existing file beneath `workspaceRoot` read-only with `O_NOFOLLOW | O_NONBLOCK`
    /// for SHA-256 verification before atomic replacement/deletion.
    pub fn open_existing_rw_beneath(
        &self,
        rel: &Path,
        raw_for_err: &str,
    ) -> Result<File, RpcError> {
        let flags = libc::O_RDONLY | libc::O_NOFOLLOW | libc::O_NONBLOCK | libc::O_CLOEXEC;
        match openat2_beneath(&self.dir_fd, rel, flags, 0) {
            Ok(fd) => Ok(File::from(fd)),
            Err(err) if is_escape_errno(&err) => Err(path_denied(
                raw_for_err,
                format!("openat2 blocked path: {err}"),
            )),
            Err(err) if err.kind() == io::ErrorKind::NotFound => Err(RpcError::with_data(
                crate::ipc::CODE_PATCH_CONFLICT,
                format!("Patch conflict: file not found: {raw_for_err}"),
                json!({
                    "errorName": crate::ipc::ERR_NAME_PATCH_CONFLICT,
                    "path": raw_for_err,
                }),
            )),
            Err(err) if err.raw_os_error() == Some(libc::ENOSYS) => {
                open_beneath_nofollow(&self.dir_fd, rel, flags, 0)
                    .map(File::from)
                    .map_err(|e| {
                        if is_escape_errno(&e) {
                            path_denied(raw_for_err, format!("symlink traversal denied: {e}"))
                        } else {
                            RpcError::with_data(
                                crate::ipc::CODE_PATCH_CONFLICT,
                                format!("Patch conflict: cannot open {raw_for_err}: {e}"),
                                json!({
                                    "errorName": crate::ipc::ERR_NAME_PATCH_CONFLICT,
                                    "path": raw_for_err,
                                }),
                            )
                        }
                    })
            }
            Err(err) => Err(RpcError::with_data(
                crate::ipc::CODE_PATCH_CONFLICT,
                format!("Patch conflict: cannot open {raw_for_err}: {err}"),
                json!({
                    "errorName": crate::ipc::ERR_NAME_PATCH_CONFLICT,
                    "path": raw_for_err,
                }),
            )),
        }
    }

    /// Opens the parent directory of `rel` beneath `workspaceRoot` using `openat2(RESOLVE_BENEATH)`
    /// (with `O_NOFOLLOW` fallback) and returns `(parent_dir_fd, file_name_cstr)`.
    pub fn open_parent_dir_beneath(
        &self,
        rel: &Path,
        raw_for_err: &str,
    ) -> Result<(OwnedFd, CString), RpcError> {
        let file_name = rel
            .file_name()
            .ok_or_else(|| path_denied(raw_for_err, "missing file name"))?;
        let c_name = CString::new(file_name.as_bytes())
            .map_err(|_| path_denied(raw_for_err, "NUL in file name"))?;
        let dir_fd = match rel.parent() {
            Some(p) if !p.as_os_str().is_empty() && p != Path::new(".") => {
                let flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC;
                match openat2_beneath(&self.dir_fd, p, flags, 0) {
                    Ok(fd) => fd,
                    Err(e) if e.raw_os_error() == Some(libc::ENOSYS) => {
                        open_beneath_nofollow(&self.dir_fd, p, flags, 0).map_err(|err| {
                            path_denied(raw_for_err, format!("open parent: {err}"))
                        })?
                    }
                    Err(e) => {
                        return Err(path_denied(raw_for_err, format!("open parent: {e}")));
                    }
                }
            }
            _ => open_fresh_dir_dot(&self.dir_fd)
                .map_err(|e| path_denied(raw_for_err, format!("reopen workspace fd: {e}")))?,
        };
        Ok((dir_fd, c_name))
    }
}

fn open_beneath_nofollow(
    root_fd: &OwnedFd,
    rel: &Path,
    final_flags: libc::c_int,
    mode: libc::mode_t,
) -> Result<OwnedFd, io::Error> {
    let comps: Vec<&OsStr> = rel
        .components()
        .filter_map(|c| match c {
            Component::Normal(s) => Some(s),
            _ => None,
        })
        .collect();
    if comps.is_empty() {
        return open_fresh_dir_dot(root_fd);
    }
    let mut cur_fd = root_fd.try_clone()?;
    for (idx, seg) in comps.iter().enumerate() {
        let c_seg = CString::new(seg.as_bytes())
            .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "NUL in path"))?;
        let is_last = idx + 1 == comps.len();
        let flags = if is_last {
            final_flags | libc::O_NOFOLLOW | libc::O_CLOEXEC
        } else {
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_NOFOLLOW | libc::O_CLOEXEC
        };
        // SAFETY: `cur_fd` is a valid directory fd and `c_seg` is NUL-terminated.
        let next = unsafe { libc::openat(cur_fd.as_raw_fd(), c_seg.as_ptr(), flags, mode) };
        if next < 0 {
            return Err(io::Error::last_os_error());
        }
        // SAFETY: `next >= 0` is a newly opened owned fd.
        cur_fd = unsafe { OwnedFd::from_raw_fd(next) };
    }
    Ok(cur_fd)
}

pub fn is_git_rel_path(rel: &Path) -> bool {
    rel.components()
        .any(|c| matches!(c, Component::Normal(seg) if seg == OsStr::new(".git")))
}

pub fn path_to_slash(p: &Path) -> String {
    let mut parts = Vec::new();
    for c in p.components() {
        if let Component::Normal(s) = c {
            parts.push(s.to_string_lossy().into_owned());
        }
    }
    parts.join("/")
}

pub fn path_denied(path: &str, detail: impl Into<String>) -> RpcError {
    let detail = detail.into();
    RpcError::with_data(
        CODE_SANDBOX_PATH_DENIED,
        format!("Path access denied ({path}): {detail}"),
        json!({
            "errorName": ERR_NAME_SANDBOX_PATH_DENIED,
            "path": path,
        }),
    )
}

fn err_not_found(path: &str) -> RpcError {
    RpcError::new(
        crate::ipc::CODE_INVALID_PARAMS,
        format!("Invalid params: path not found: {path}"),
    )
}

fn err_not_found_or_io(path: &str, err: io::Error) -> RpcError {
    RpcError::new(
        crate::ipc::CODE_INVALID_PARAMS,
        format!("cannot open {path}: {err}"),
    )
}

fn is_escape_errno(err: &io::Error) -> bool {
    matches!(
        err.raw_os_error(),
        Some(libc::EXDEV | libc::ELOOP | libc::EPERM)
    )
}

fn open_fresh_dir_dot(dir_fd: &OwnedFd) -> Result<OwnedFd, io::Error> {
    let flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC;
    // SAFETY: `dir_fd` is a valid open directory fd and `"."` is a valid NUL-terminated C string.
    let fd = unsafe { libc::openat(dir_fd.as_raw_fd(), c".".as_ptr(), flags) };
    if fd < 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: `fd >= 0` is a newly opened owned file descriptor.
    Ok(unsafe { OwnedFd::from_raw_fd(fd) })
}

fn open_dir_fd(path: &Path) -> Result<OwnedFd, io::Error> {
    let c_path = CString::new(path.as_os_str().as_bytes())
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "NUL in path"))?;
    // SAFETY: `c_path` is a valid NUL-terminated string and `open` is a standard POSIX syscall.
    let fd = unsafe {
        libc::open(
            c_path.as_ptr(),
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
        )
    };
    if fd < 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: `fd` was just returned as a valid owned file descriptor from `libc::open`.
    Ok(unsafe { OwnedFd::from_raw_fd(fd) })
}

#[repr(C)]
struct OpenHow {
    flags: u64,
    mode: u64,
    resolve: u64,
}

fn openat2_beneath(
    dir_fd: &OwnedFd,
    rel: &Path,
    flags: libc::c_int,
    mode: libc::mode_t,
) -> Result<OwnedFd, io::Error> {
    const RESOLVE_BENEATH: u64 = 0x08;
    const RESOLVE_NO_MAGICLINKS: u64 = 0x02;

    let c_rel = CString::new(rel.as_os_str().as_bytes())
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "NUL in path"))?;
    let how = OpenHow {
        flags: flags as u64,
        mode: mode as u64,
        resolve: RESOLVE_BENEATH | RESOLVE_NO_MAGICLINKS,
    };

    // SAFETY: `SYS_openat2` takes an open directory fd, NUL-terminated relative path, and
    // pointer + size of `OpenHow`.
    let rc = unsafe {
        libc::syscall(
            libc::SYS_openat2,
            dir_fd.as_raw_fd(),
            c_rel.as_ptr(),
            std::ptr::addr_of!(how),
            std::mem::size_of::<OpenHow>(),
        )
    };
    if rc < 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: `rc >= 0` is a newly opened owned fd.
    Ok(unsafe { OwnedFd::from_raw_fd(rc as libc::c_int) })
}
