//! Real workspace filesystem handlers: `fs.read`, `fs.search`, and `fs.patch`.

use crate::crypto::sha256_hex;
use crate::ipc::{
    CODE_INVALID_PARAMS, CODE_PATCH_CONFLICT, ERR_NAME_PATCH_CONFLICT, FsEntryKind, FsListEntry,
    FsListParams, FsListResult, FsPatchFileResult, FsPatchHunk, FsPatchOperation, FsPatchParams,
    FsPatchResult, FsReadParams, FsReadResult, FsSearchMatch, FsSearchParams, FsSearchResult,
    MAX_FRAME_BYTES, RpcError, SandboxProfile, SearchMode,
};
use crate::path_guard::{WorkspaceRoot, is_git_rel_path, path_denied, path_to_slash};
use crate::regex_engine::{CompiledRegex, match_glob};
use memchr::memmem;
use serde_json::json;
use std::collections::{BTreeMap, HashSet, VecDeque};
use std::ffi::{CStr, CString};
use std::fs::{self, File};
use std::io::{self, Read, Write};
use std::os::fd::{AsRawFd, FromRawFd, IntoRawFd, OwnedFd};
use std::os::unix::ffi::OsStrExt;
use std::os::unix::fs::{MetadataExt, PermissionsExt};
use std::path::{Component, Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::Instant;

const DEFAULT_READ_MAX_BYTES: usize = 256 * 1024;
const HARD_MAX_READ_BYTES: usize = MAX_FRAME_BYTES / 2;
const HARD_MAX_PATCH_FILE_BYTES: usize = MAX_FRAME_BYTES;
const DEFAULT_LIST_DEPTH: usize = 2;
const MAX_LIST_DEPTH: usize = 4;
const DEFAULT_LIST_MAX_ENTRIES: usize = 200;
const HARD_MAX_LIST_ENTRIES: usize = 2000;
const HARD_MAX_SEARCH_RESULTS: usize = 5000;
const HARD_MAX_SEARCH_FILE_BYTES: u64 = 2 * 1024 * 1024;
const HARD_MAX_SEARCH_TOTAL_BYTES: usize = 4 * 1024 * 1024;
const MAX_SEARCH_LINE_CHARS: usize = 1024;

static TMP_SEQ: AtomicU64 = AtomicU64::new(1);

pub fn handle_fs_read(
    root: &WorkspaceRoot,
    params: FsReadParams,
) -> Result<FsReadResult, RpcError> {
    if params.start_line == Some(0) {
        return Err(RpcError::new(
            CODE_INVALID_PARAMS,
            "Invalid params: startLine must be >= 1",
        ));
    }
    if let (Some(s), Some(e)) = (params.start_line, params.end_line)
        && e < s
    {
        return Err(RpcError::new(
            CODE_INVALID_PARAMS,
            "Invalid params: endLine must be >= startLine",
        ));
    }
    let max_bytes = match params.max_bytes {
        Some(0) => {
            return Err(RpcError::new(
                CODE_INVALID_PARAMS,
                "Invalid params: maxBytes must be positive",
            ));
        }
        Some(n) => usize::try_from(n)
            .unwrap_or(HARD_MAX_READ_BYTES)
            .min(HARD_MAX_READ_BYTES),
        None => DEFAULT_READ_MAX_BYTES,
    };

    let resolved = root.resolve_existing(&params.path, false)?;
    let file = root.open_read_beneath(&resolved.rel, &params.path)?;
    let meta = file.metadata().map_err(|e| {
        RpcError::new(
            CODE_INVALID_PARAMS,
            format!("cannot stat {}: {e}", params.path),
        )
    })?;
    if !meta.is_file() {
        return Err(RpcError::new(
            CODE_INVALID_PARAMS,
            format!("Invalid params: {} is not a regular file", params.path),
        ));
    }
    let max_file_read = HARD_MAX_READ_BYTES * 4;
    if meta.len() > max_file_read as u64 {
        return Err(RpcError::new(
            CODE_INVALID_PARAMS,
            format!(
                "Invalid params: {} exceeds maximum readable file size",
                params.path
            ),
        ));
    }

    let mut raw = Vec::with_capacity(usize::try_from(meta.len()).unwrap_or(0));
    (&file)
        .take((max_file_read as u64) + 1)
        .read_to_end(&mut raw)
        .map_err(|e| {
            RpcError::new(
                CODE_INVALID_PARAMS,
                format!("cannot read {}: {e}", params.path),
            )
        })?;
    if raw.len() > max_file_read {
        return Err(RpcError::new(
            CODE_INVALID_PARAMS,
            format!(
                "Invalid params: {} exceeds maximum readable file size",
                params.path
            ),
        ));
    }

    let sha256 = sha256_hex(&raw);
    let text = std::str::from_utf8(&raw).map_err(|_| {
        RpcError::new(
            CODE_INVALID_PARAMS,
            format!("Invalid params: {} is not valid UTF-8 text", params.path),
        )
    })?;

    let start_idx = params
        .start_line
        .map(|s| s.saturating_sub(1) as usize)
        .unwrap_or(0);
    let end_idx = params.end_line.map(|e| e as usize).unwrap_or(usize::MAX);

    let mut content = String::new();
    let mut truncated = false;
    let mut total_lines = 0u32;
    for (index, line) in text.split_inclusive('\n').enumerate() {
        total_lines = total_lines.saturating_add(1);
        if index < start_idx || index >= end_idx || truncated {
            continue;
        }
        let remaining = max_bytes - content.len();
        if line.len() <= remaining {
            content.push_str(line);
        } else {
            let mut cut = remaining;
            while !line.is_char_boundary(cut) {
                cut -= 1;
            }
            content.push_str(&line[..cut]);
            truncated = true;
        }
    }

    Ok(FsReadResult {
        path: resolved.rel_display,
        sha256,
        content,
        truncated,
        total_lines,
    })
}

struct WorkspaceIgnore {
    rules: ignore::gitignore::Gitignore,
    digest: String,
}

impl WorkspaceIgnore {
    fn load(root: &WorkspaceRoot) -> Result<Self, RpcError> {
        let invalid = || {
            RpcError::new(
                CODE_INVALID_PARAMS,
                "invalid, unreadable or oversized .vaskignore",
            )
        };
        let dir = root.open_dir_beneath(Path::new("."), ".")?;
        // SAFETY: dir is live and the fixed filename is NUL-terminated. Never follow
        // a symlink or block waiting on a workspace-supplied pipe.
        let fd = unsafe {
            libc::openat(
                dir.as_raw_fd(),
                c".vaskignore".as_ptr(),
                libc::O_RDONLY | libc::O_NONBLOCK | libc::O_CLOEXEC | libc::O_NOFOLLOW,
            )
        };
        let mut data = String::new();
        if fd < 0 {
            if io::Error::last_os_error().kind() != io::ErrorKind::NotFound {
                return Err(invalid());
            }
        } else {
            // SAFETY: openat returned a fresh descriptor, transferred once to File.
            let file = unsafe { File::from_raw_fd(fd) };
            if !file.metadata().map_err(|_| invalid())?.is_file() {
                return Err(invalid());
            }
            file.take(65537)
                .read_to_string(&mut data)
                .map_err(|_| invalid())?;
            if data.len() > 65536 || data.contains(char::from(0)) {
                return Err(invalid());
            }
        }
        let mut builder = ignore::gitignore::GitignoreBuilder::new(root.path());
        for (i, line) in data.lines().enumerate() {
            if i >= 2048 || line.len() > 4096 {
                return Err(invalid());
            }
            builder.add_line(None, line).map_err(|_| invalid())?;
        }
        Ok(Self {
            rules: builder.build().map_err(|_| invalid())?,
            digest: sha256_hex(data.as_bytes()),
        })
    }
    fn excludes(&self, path: &Path, is_dir: bool) -> bool {
        path == Path::new(".vaskignore")
            || self
                .rules
                .matched_path_or_any_parents(path, is_dir)
                .is_ignore()
    }
}

pub fn handle_fs_list(
    root: &WorkspaceRoot,
    params: FsListParams,
) -> Result<FsListResult, RpcError> {
    let ignore = if params.respect_vaskignore.unwrap_or(false) {
        Some(WorkspaceIgnore::load(root)?)
    } else {
        None
    };
    let max_depth = match params.depth {
        Some(0) => {
            return Err(RpcError::new(
                CODE_INVALID_PARAMS,
                "Invalid params: depth must be >= 1",
            ));
        }
        Some(d) => (d as usize).min(MAX_LIST_DEPTH),
        None => DEFAULT_LIST_DEPTH,
    };
    let max_entries = match params.max_entries {
        Some(0) => {
            return Err(RpcError::new(
                CODE_INVALID_PARAMS,
                "Invalid params: maxEntries must be positive",
            ));
        }
        Some(n) => usize::try_from(n)
            .unwrap_or(HARD_MAX_LIST_ENTRIES)
            .min(HARD_MAX_LIST_ENTRIES),
        None => DEFAULT_LIST_MAX_ENTRIES,
    };

    let raw_path = if params.path.is_empty() {
        "."
    } else {
        params.path.as_str()
    };
    let resolved = root.resolve_existing(raw_path, true)?;
    let root_dir_fd = root.open_dir_beneath(&resolved.rel, raw_path)?;

    if crate::path_guard::is_git_rel_path(&resolved.rel) {
        return Ok(FsListResult {
            ignore_digest: ignore.map(|i| i.digest),
            path: resolved.rel_display,
            entries: Vec::new(),
            truncated: false,
        });
    }

    let mut entries = Vec::new();
    let mut visited_dirs = HashSet::new();
    if let Ok(st) = fstat_fd(root_dir_fd.as_raw_fd()) {
        visited_dirs.insert((st.st_dev, st.st_ino));
    }

    let start_rel = if resolved.rel == Path::new(".") {
        PathBuf::new()
    } else {
        resolved.rel.clone()
    };

    let mut queue = VecDeque::new();
    queue.push_back((root_dir_fd, start_rel, 1usize));

    while let Some((dir_fd, dir_rel, depth)) = queue.pop_front() {
        let Ok(dir_stream) = DirStream::from_owned_fd(dir_fd) else {
            continue;
        };
        let parent_raw_fd = dir_stream.dir_fd();
        let names = dir_stream.read_sorted_names();

        for (name, c_name) in names {
            if name == ".git" {
                continue;
            }
            let Ok(sym_st) = fstatat_nofollow(parent_raw_fd, &c_name) else {
                continue;
            };

            let file_type = sym_st.st_mode & libc::S_IFMT;
            let entry_rel = dir_rel.join(&name);
            if let Some(rules) = &ignore
                && (file_type == libc::S_IFLNK
                    || rules.excludes(&entry_rel, file_type == libc::S_IFDIR))
            {
                continue;
            }
            let entry_rel_slash = path_to_slash(&entry_rel);

            let (is_real_dir, kind, size) = if file_type == libc::S_IFLNK {
                // Verify symlink target remains strictly inside workspaceRoot and outside .git,
                // never following symlinks outside the workspace or descending into dir symlinks.
                let Ok(target_res) = root.resolve_existing(&entry_rel_slash, false) else {
                    continue;
                };
                if is_git_rel_path(&target_res.rel) {
                    continue;
                }
                if let Ok(st) = root.stat_beneath(&target_res.rel, &entry_rel_slash) {
                    let target_ft = st.st_mode & libc::S_IFMT;
                    if target_ft == libc::S_IFDIR {
                        (false, FsEntryKind::Dir, None)
                    } else if target_ft == libc::S_IFREG {
                        (
                            false,
                            FsEntryKind::File,
                            Some(u64::try_from(st.st_size).unwrap_or(0)),
                        )
                    } else {
                        continue;
                    }
                } else {
                    continue;
                }
            } else if file_type == libc::S_IFDIR {
                (true, FsEntryKind::Dir, None)
            } else if file_type == libc::S_IFREG {
                (
                    false,
                    FsEntryKind::File,
                    Some(u64::try_from(sym_st.st_size).unwrap_or(0)),
                )
            } else {
                continue;
            };

            if entries.len() >= max_entries {
                return Ok(FsListResult {
                    ignore_digest: ignore.map(|i| i.digest),
                    path: resolved.rel_display,
                    entries,
                    truncated: true,
                });
            }

            entries.push(FsListEntry {
                path: entry_rel_slash,
                name,
                kind,
                size,
            });

            if is_real_dir
                && depth < max_depth
                && visited_dirs.insert((sym_st.st_dev, sym_st.st_ino))
                && let Ok(child_fd) = openat_dir_nofollow(parent_raw_fd, &c_name)
            {
                queue.push_back((child_fd, entry_rel, depth + 1));
            }
        }
    }

    Ok(FsListResult {
        ignore_digest: ignore.map(|i| i.digest),
        path: resolved.rel_display,
        entries,
        truncated: false,
    })
}

struct DirStream {
    ptr: *mut libc::DIR,
}

impl DirStream {
    fn from_owned_fd(fd: OwnedFd) -> io::Result<Self> {
        let raw = fd.into_raw_fd();
        // SAFETY: `raw` is a valid, open directory file descriptor; `fdopendir` takes
        // ownership on success. On failure we reconstruct `OwnedFd` to close it without leaking.
        let ptr = unsafe { libc::fdopendir(raw) };
        if ptr.is_null() {
            let err = io::Error::last_os_error();
            // SAFETY: `fdopendir` failed, so `raw` is still owned by us.
            let _ = unsafe { OwnedFd::from_raw_fd(raw) };
            return Err(err);
        }
        Ok(Self { ptr })
    }

    fn dir_fd(&self) -> libc::c_int {
        // SAFETY: `self.ptr` is a valid open `DIR*` until `Drop` calls `closedir`.
        unsafe { libc::dirfd(self.ptr) }
    }

    fn read_sorted_names(&self) -> Vec<(String, CString)> {
        let mut names = Vec::new();
        loop {
            // SAFETY: `self.ptr` is a valid open `DIR*`. `readdir` returns NULL at end-of-stream.
            let ent = unsafe { libc::readdir(self.ptr) };
            if ent.is_null() {
                break;
            }
            // SAFETY: `ent` is non-null and `d_name` is a NUL-terminated C string.
            let cname = unsafe { CStr::from_ptr((*ent).d_name.as_ptr()) };
            let bytes = cname.to_bytes();
            if bytes == b"." || bytes == b".." {
                continue;
            }
            let display = String::from_utf8_lossy(bytes).into_owned();
            names.push((display, cname.to_owned()));
        }
        names.sort_by(|a, b| {
            a.0.cmp(&b.0)
                .then_with(|| a.1.as_bytes().cmp(b.1.as_bytes()))
        });
        names
    }
}

impl Drop for DirStream {
    fn drop(&mut self) {
        // SAFETY: `self.ptr` is a valid `DIR*` opened by `fdopendir` and closed once here.
        unsafe {
            let _ = libc::closedir(self.ptr);
        }
    }
}

fn fstat_fd(fd: libc::c_int) -> io::Result<libc::stat> {
    let mut st = std::mem::MaybeUninit::<libc::stat>::uninit();
    // SAFETY: `fd` is a valid open descriptor and `st` points to writable `libc::stat` storage.
    let rc = unsafe { libc::fstat(fd, st.as_mut_ptr()) };
    if rc < 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: `fstat` succeeded and initialized `st`.
    Ok(unsafe { st.assume_init() })
}

fn fstatat_nofollow(dir_fd: libc::c_int, name: &CStr) -> io::Result<libc::stat> {
    let mut st = std::mem::MaybeUninit::<libc::stat>::uninit();
    // SAFETY: `dir_fd` is a valid directory fd, `name` is NUL-terminated, and `st` is writable.
    let rc = unsafe {
        libc::fstatat(
            dir_fd,
            name.as_ptr(),
            st.as_mut_ptr(),
            libc::AT_SYMLINK_NOFOLLOW,
        )
    };
    if rc < 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: `fstatat` succeeded and initialized `st`.
    Ok(unsafe { st.assume_init() })
}

fn openat_dir_nofollow(dir_fd: libc::c_int, name: &CStr) -> io::Result<OwnedFd> {
    // SAFETY: `dir_fd` is a valid directory fd and `name` is NUL-terminated.
    let fd = unsafe {
        libc::openat(
            dir_fd,
            name.as_ptr(),
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_NOFOLLOW | libc::O_CLOEXEC,
        )
    };
    if fd < 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: `fd >= 0` is a newly opened owned file descriptor.
    Ok(unsafe { OwnedFd::from_raw_fd(fd) })
}

pub fn handle_fs_search(
    root: &WorkspaceRoot,
    params: FsSearchParams,
) -> Result<FsSearchResult, RpcError> {
    if params.query.is_empty() {
        return Err(RpcError::new(
            CODE_INVALID_PARAMS,
            "Invalid params: query must not be empty",
        ));
    }
    if params.max_results == 0 {
        return Err(RpcError::new(
            CODE_INVALID_PARAMS,
            "Invalid params: maxResults must be positive",
        ));
    }
    let max_results = (params.max_results as usize).min(HARD_MAX_SEARCH_RESULTS);

    let ignore = WorkspaceIgnore::load(root)?;
    let matcher = SearchMatcher::new(&params.query, params.mode, params.case_sensitive)?;
    let started = Instant::now();

    let mut files = Vec::new();
    let mut visited_dirs = HashSet::new();
    if let Ok(meta) = fs::metadata(root.path()) {
        visited_dirs.insert((meta.dev(), meta.ino()));
    }
    collect_workspace_files(
        &ignore,
        root.path(),
        root.path(),
        params.include_hidden,
        params.glob.as_deref(),
        &mut visited_dirs,
        &mut files,
    );
    files.sort();
    files.dedup();

    let mut matches = Vec::new();
    let mut total_bytes = 0usize;
    let mut truncated = false;

    for rel_path in files {
        if matches.len() >= max_results || total_bytes >= HARD_MAX_SEARCH_TOTAL_BYTES {
            truncated = true;
            break;
        }
        let Ok(file) = root.open_read_beneath(&rel_path, &path_to_slash(&rel_path)) else {
            continue;
        };
        let Ok(meta) = file.metadata() else {
            continue;
        };
        if !meta.is_file() || meta.len() > HARD_MAX_SEARCH_FILE_BYTES {
            continue;
        }

        let mut buf = Vec::with_capacity(usize::try_from(meta.len()).unwrap_or(0));
        if (&file)
            .take(HARD_MAX_SEARCH_FILE_BYTES + 1)
            .read_to_end(&mut buf)
            .is_err()
        {
            continue;
        }
        // Skip binary files containing NUL bytes or invalid UTF-8.
        if buf.contains(&0) {
            continue;
        }
        let Ok(text) = std::str::from_utf8(&buf) else {
            continue;
        };

        let rel_slash = path_to_slash(&rel_path);
        for (line_idx, raw_line) in text.lines().enumerate() {
            let line_clean = raw_line.strip_suffix('\r').unwrap_or(raw_line);
            if let Some(byte_col) = matcher.find_column(line_clean) {
                let col_1based = line_clean[..byte_col].chars().count() + 1;
                let line_text = truncate_chars(line_clean, MAX_SEARCH_LINE_CHARS);
                total_bytes += rel_slash.len() + line_text.len() + 32;
                if total_bytes > HARD_MAX_SEARCH_TOTAL_BYTES {
                    truncated = true;
                    break;
                }
                matches.push(FsSearchMatch {
                    path: rel_slash.clone(),
                    line: u32::try_from(line_idx + 1).unwrap_or(u32::MAX),
                    column: u32::try_from(col_1based).unwrap_or(u32::MAX),
                    line_text,
                });
                if matches.len() >= max_results {
                    truncated = true;
                    break;
                }
            }
        }
    }

    let duration_ms = u64::try_from(started.elapsed().as_millis()).unwrap_or(u64::MAX);
    Ok(FsSearchResult {
        matches,
        truncated,
        duration_ms,
    })
}

enum SearchMatcher {
    LiteralSensitive(Vec<u8>),
    LiteralInsensitive(String),
    Regex(CompiledRegex),
}

impl SearchMatcher {
    fn new(query: &str, mode: SearchMode, case_sensitive: bool) -> Result<Self, RpcError> {
        match mode {
            SearchMode::Literal => {
                if case_sensitive {
                    Ok(Self::LiteralSensitive(query.as_bytes().to_vec()))
                } else {
                    Ok(Self::LiteralInsensitive(query.to_lowercase()))
                }
            }
            SearchMode::Regex => {
                let compiled = CompiledRegex::compile(query, case_sensitive).map_err(|e| {
                    RpcError::new(
                        CODE_INVALID_PARAMS,
                        format!("Invalid params: invalid regex: {e}"),
                    )
                })?;
                Ok(Self::Regex(compiled))
            }
        }
    }

    fn find_column(&self, line: &str) -> Option<usize> {
        match self {
            Self::LiteralSensitive(needle) => memmem::find(line.as_bytes(), needle),
            Self::LiteralInsensitive(needle_lower) => {
                // Keep byte index aligned with `line` when ASCII, fallback to lowercased char offset.
                if line.is_ascii() && needle_lower.is_ascii() {
                    let lower = line.to_ascii_lowercase();
                    memmem::find(lower.as_bytes(), needle_lower.as_bytes())
                } else {
                    let lower_line = line.to_lowercase();
                    let idx = lower_line.find(needle_lower)?;
                    let char_idx = lower_line[..idx].chars().count();
                    line.char_indices().nth(char_idx).map(|(b, _)| b)
                }
            }
            Self::Regex(re) => re.find_line(line).map(|(start, _)| start),
        }
    }
}

fn collect_workspace_files(
    ignore: &WorkspaceIgnore,
    canon_root: &Path,
    dir: &Path,
    include_hidden: bool,
    glob: Option<&str>,
    visited_dirs: &mut HashSet<(u64, u64)>,
    out: &mut Vec<PathBuf>,
) {
    let Ok(entries) = fs::read_dir(dir) else {
        return;
    };
    for entry in entries.flatten() {
        let name = entry.file_name();
        let name_str = name.to_string_lossy();

        // Always skip .git regardless of includeHidden.
        if name_str == ".git" {
            continue;
        }
        if !include_hidden && name_str.starts_with('.') {
            continue;
        }

        let path = entry.path();
        let Ok(sym_meta) = fs::symlink_metadata(&path) else {
            continue;
        };

        // Resolve symlinks only if target stays strictly inside canonical workspaceRoot.
        let (is_dir, is_file, real_meta, open_rel_opt) = if sym_meta.file_type().is_symlink() {
            let Ok(target_canon) = fs::canonicalize(&path) else {
                continue;
            };
            if !target_canon.starts_with(canon_root) {
                continue;
            }
            let Ok(canon_rel) = target_canon.strip_prefix(canon_root) else {
                continue;
            };
            if is_git_rel_path(canon_rel) {
                continue;
            }
            let Ok(m) = fs::metadata(&target_canon) else {
                continue;
            };
            (m.is_dir(), m.is_file(), m, Some(canon_rel.to_path_buf()))
        } else {
            (sym_meta.is_dir(), sym_meta.is_file(), sym_meta, None)
        };

        let Ok(relative) = path.strip_prefix(canon_root) else {
            continue;
        };
        if ignore.excludes(relative, is_dir)
            || open_rel_opt
                .as_ref()
                .is_some_and(|target| ignore.excludes(target, is_dir))
        {
            continue;
        }
        if is_dir {
            if visited_dirs.insert((real_meta.dev(), real_meta.ino())) {
                let next_dir = open_rel_opt
                    .as_ref()
                    .map(|rel| canon_root.join(rel))
                    .unwrap_or(path);
                collect_workspace_files(
                    ignore,
                    canon_root,
                    &next_dir,
                    include_hidden,
                    glob,
                    visited_dirs,
                    out,
                );
            }
        } else if is_file && let Ok(rel) = path.strip_prefix(canon_root) {
            let rel_slash = path_to_slash(rel);
            if let Some(pat) = glob
                && !match_glob(pat, &rel_slash)
            {
                continue;
            }
            // Store canonical workspace-relative path so open_read_beneath succeeds on both
            // openat2 and ENOSYS O_NOFOLLOW fallback kernels.
            out.push(open_rel_opt.unwrap_or_else(|| rel.to_path_buf()));
        }
    }
}

fn truncate_chars(s: &str, max_chars: usize) -> String {
    let mut end = s.len();
    for (idx, (byte_pos, _)) in s.char_indices().enumerate() {
        if idx == max_chars {
            end = byte_pos;
            break;
        }
    }
    s[..end].to_string()
}

// ============================================================================
// fs.patch: optimistic SHA-256 verification, atomic temp+fsync+rename, rollback
// ============================================================================

#[derive(Debug, Clone)]
enum VirtualEntry {
    Existing { bytes: Vec<u8>, sha256: String },
    Created { bytes: Vec<u8> },
    Deleted,
}

#[derive(Debug, Clone)]
enum PlannedMutation {
    WriteFile {
        rel: PathBuf,
        new_bytes: Vec<u8>,
        old_bytes: Option<Vec<u8>>,
        expected_old_sha256: Option<String>,
    },
    Rename {
        old_rel: PathBuf,
        new_rel: PathBuf,
        old_bytes: Vec<u8>,
        expected_old_sha256: String,
    },
    Delete {
        rel: PathBuf,
        old_bytes: Vec<u8>,
        expected_old_sha256: String,
    },
}

pub fn handle_fs_patch(
    root: &WorkspaceRoot,
    params: FsPatchParams,
) -> Result<FsPatchResult, RpcError> {
    if params.call_id.trim().is_empty() {
        return Err(RpcError::new(
            CODE_INVALID_PARAMS,
            "Invalid params: callId must not be empty",
        ));
    }
    if params.operations.is_empty() {
        return Err(RpcError::new(
            CODE_INVALID_PARAMS,
            "Invalid params: operations must not be empty",
        ));
    }

    // Phase 1: Validate all paths, expectedSha256 preconditions, and hunk contexts against a
    // virtual state map before modifying any file on disk.
    let mut state: BTreeMap<PathBuf, VirtualEntry> = BTreeMap::new();
    let mut file_results: Vec<FsPatchFileResult> = Vec::with_capacity(params.operations.len());
    let mut mutations: Vec<PlannedMutation> = Vec::with_capacity(params.operations.len());

    for op in &params.operations {
        match op {
            FsPatchOperation::Create {
                path,
                content,
                expected_sha256,
            } => {
                let target = root.resolve_write_target(path)?;
                let entry = load_virtual_entry(root, &target.rel, path, &mut state)?;
                match entry {
                    Some(VirtualEntry::Existing { .. }) | Some(VirtualEntry::Created { .. }) => {
                        return Err(patch_conflict(
                            path,
                            format!("Patch conflict: create target already exists: {path}"),
                        ));
                    }
                    _ => {}
                }
                if let Some(exp) = expected_sha256 {
                    let empty_sha = sha256_hex(b"");
                    if !exp.eq_ignore_ascii_case(&empty_sha) {
                        return Err(patch_conflict(
                            path,
                            format!("Patch conflict: expectedSha256 mismatch on create: {path}"),
                        ));
                    }
                }

                let new_bytes = content.as_bytes().to_vec();
                let new_sha = sha256_hex(&new_bytes);
                let delta = i64::try_from(new_bytes.len()).unwrap_or(i64::MAX);

                state.insert(
                    target.rel.clone(),
                    VirtualEntry::Created {
                        bytes: new_bytes.clone(),
                    },
                );
                mutations.push(PlannedMutation::WriteFile {
                    rel: target.rel,
                    new_bytes,
                    old_bytes: None,
                    expected_old_sha256: None,
                });
                file_results.push(FsPatchFileResult {
                    path: target.rel_display,
                    new_sha256: Some(new_sha),
                    bytes_delta: delta,
                });
            }
            FsPatchOperation::Replace {
                path,
                expected_sha256,
                hunks,
            } => {
                if hunks.is_empty() {
                    return Err(RpcError::new(
                        CODE_INVALID_PARAMS,
                        format!("Invalid params: replace operation for {path} requires hunks"),
                    ));
                }
                let target = root.resolve_write_target(path)?;
                let entry =
                    load_virtual_entry(root, &target.rel, path, &mut state)?.ok_or_else(|| {
                        patch_conflict(path, format!("Patch conflict: file not found: {path}"))
                    })?;

                let (old_bytes, current_sha) = match entry {
                    VirtualEntry::Existing { bytes, sha256 } => (bytes, sha256),
                    VirtualEntry::Created { bytes } => {
                        let s = sha256_hex(&bytes);
                        (bytes, s)
                    }
                    VirtualEntry::Deleted => {
                        return Err(patch_conflict(
                            path,
                            format!("Patch conflict: file was deleted in earlier op: {path}"),
                        ));
                    }
                };

                if let Some(exp) = expected_sha256
                    && !exp.eq_ignore_ascii_case(&current_sha)
                {
                    return Err(patch_conflict(
                        path,
                        format!("Patch conflict: expectedSha256 mismatch for {path}"),
                    ));
                }

                let old_text = std::str::from_utf8(&old_bytes).map_err(|_| {
                    patch_conflict(path, format!("Patch conflict: {path} is not valid UTF-8"))
                })?;
                let new_text = apply_hunks(old_text, hunks, path)?;
                let new_bytes = new_text.into_bytes();
                let new_sha = sha256_hex(&new_bytes);
                let delta = i64::try_from(new_bytes.len()).unwrap_or(0)
                    - i64::try_from(old_bytes.len()).unwrap_or(0);

                state.insert(
                    target.rel.clone(),
                    VirtualEntry::Existing {
                        bytes: new_bytes.clone(),
                        sha256: new_sha.clone(),
                    },
                );
                mutations.push(PlannedMutation::WriteFile {
                    rel: target.rel,
                    new_bytes,
                    old_bytes: Some(old_bytes),
                    expected_old_sha256: Some(current_sha),
                });
                file_results.push(FsPatchFileResult {
                    path: target.rel_display,
                    new_sha256: Some(new_sha),
                    bytes_delta: delta,
                });
            }
            FsPatchOperation::Rename {
                path,
                new_path,
                expected_sha256,
            } => {
                if new_path.is_empty() {
                    return Err(RpcError::new(
                        CODE_INVALID_PARAMS,
                        "Invalid params: rename newPath must not be empty",
                    ));
                }
                let src = root.resolve_write_target(path)?;
                let dst = root.resolve_write_target(new_path)?;

                let src_entry =
                    load_virtual_entry(root, &src.rel, path, &mut state)?.ok_or_else(|| {
                        patch_conflict(
                            path,
                            format!("Patch conflict: rename source missing: {path}"),
                        )
                    })?;
                let (old_bytes, current_sha) = match src_entry {
                    VirtualEntry::Existing { bytes, sha256 } => (bytes, sha256),
                    VirtualEntry::Created { bytes } => {
                        let s = sha256_hex(&bytes);
                        (bytes, s)
                    }
                    VirtualEntry::Deleted => {
                        return Err(patch_conflict(
                            path,
                            format!("Patch conflict: rename source already deleted: {path}"),
                        ));
                    }
                };
                if let Some(exp) = expected_sha256
                    && !exp.eq_ignore_ascii_case(&current_sha)
                {
                    return Err(patch_conflict(
                        path,
                        format!("Patch conflict: expectedSha256 mismatch on rename {path}"),
                    ));
                }

                if src.rel != dst.rel {
                    let dst_entry = load_virtual_entry(root, &dst.rel, new_path, &mut state)?;
                    if matches!(
                        dst_entry,
                        Some(VirtualEntry::Existing { .. } | VirtualEntry::Created { .. })
                    ) {
                        return Err(patch_conflict(
                            new_path,
                            format!("Patch conflict: rename destination exists: {new_path}"),
                        ));
                    }
                }

                state.insert(src.rel.clone(), VirtualEntry::Deleted);
                state.insert(
                    dst.rel.clone(),
                    VirtualEntry::Existing {
                        bytes: old_bytes.clone(),
                        sha256: current_sha.clone(),
                    },
                );
                mutations.push(PlannedMutation::Rename {
                    old_rel: src.rel,
                    new_rel: dst.rel,
                    old_bytes,
                    expected_old_sha256: current_sha.clone(),
                });
                file_results.push(FsPatchFileResult {
                    path: dst.rel_display,
                    new_sha256: Some(current_sha),
                    bytes_delta: 0,
                });
            }
            FsPatchOperation::Delete {
                path,
                expected_sha256,
            } => {
                let target = root.resolve_write_target(path)?;
                let entry =
                    load_virtual_entry(root, &target.rel, path, &mut state)?.ok_or_else(|| {
                        patch_conflict(
                            path,
                            format!("Patch conflict: delete target missing: {path}"),
                        )
                    })?;
                let (old_bytes, current_sha) = match entry {
                    VirtualEntry::Existing { bytes, sha256 } => (bytes, sha256),
                    VirtualEntry::Created { bytes } => {
                        let s = sha256_hex(&bytes);
                        (bytes, s)
                    }
                    VirtualEntry::Deleted => {
                        return Err(patch_conflict(
                            path,
                            format!("Patch conflict: file already deleted: {path}"),
                        ));
                    }
                };
                if let Some(exp) = expected_sha256
                    && !exp.eq_ignore_ascii_case(&current_sha)
                {
                    return Err(patch_conflict(
                        path,
                        format!("Patch conflict: expectedSha256 mismatch on delete {path}"),
                    ));
                }

                let delta = -i64::try_from(old_bytes.len()).unwrap_or(0);
                state.insert(target.rel.clone(), VirtualEntry::Deleted);
                mutations.push(PlannedMutation::Delete {
                    rel: target.rel,
                    old_bytes,
                    expected_old_sha256: current_sha,
                });
                file_results.push(FsPatchFileResult {
                    path: target.rel_display,
                    new_sha256: None,
                    bytes_delta: delta,
                });
            }
        }
    }

    if params.dry_run {
        return Ok(FsPatchResult {
            applied: false,
            files: file_results,
        });
    }

    // Phase 2: Commit atomically (per-file temp+fsync+rename) with full rollback on any error.
    commit_mutations_atomically(root, &mutations)?;

    Ok(FsPatchResult {
        applied: true,
        files: file_results,
    })
}

fn read_bounded_regular_file(file: &File, raw_for_err: &str) -> Result<Vec<u8>, RpcError> {
    let meta = file
        .metadata()
        .map_err(|e| patch_conflict(raw_for_err, format!("cannot stat {raw_for_err}: {e}")))?;
    if !meta.is_file() {
        return Err(patch_conflict(
            raw_for_err,
            format!("Patch conflict: {raw_for_err} is not a regular file"),
        ));
    }
    if meta.len() > HARD_MAX_PATCH_FILE_BYTES as u64 {
        return Err(patch_conflict(
            raw_for_err,
            format!("Patch conflict: {raw_for_err} exceeds maximum patch file size"),
        ));
    }
    let mut bytes = Vec::with_capacity(usize::try_from(meta.len()).unwrap_or(0));
    file.take((HARD_MAX_PATCH_FILE_BYTES as u64) + 1)
        .read_to_end(&mut bytes)
        .map_err(|e| patch_conflict(raw_for_err, format!("cannot read {raw_for_err}: {e}")))?;
    if bytes.len() > HARD_MAX_PATCH_FILE_BYTES {
        return Err(patch_conflict(
            raw_for_err,
            format!("Patch conflict: {raw_for_err} exceeds maximum patch file size"),
        ));
    }
    Ok(bytes)
}

fn load_virtual_entry(
    root: &WorkspaceRoot,
    rel: &Path,
    raw_for_err: &str,
    state: &mut BTreeMap<PathBuf, VirtualEntry>,
) -> Result<Option<VirtualEntry>, RpcError> {
    if let Some(existing) = state.get(rel) {
        return Ok(Some(existing.clone()));
    }
    let st = match root.stat_beneath(rel, raw_for_err) {
        Ok(st) => st,
        Err(err) if err.code == CODE_INVALID_PARAMS && err.message.contains("path not found") => {
            return Ok(None);
        }
        Err(err) => return Err(err),
    };
    if (st.st_mode & libc::S_IFMT) != libc::S_IFREG {
        return Err(patch_conflict(
            raw_for_err,
            format!("Patch conflict: {raw_for_err} is not a regular file"),
        ));
    }
    let file = root.open_read_beneath(rel, raw_for_err)?;
    let bytes = read_bounded_regular_file(&file, raw_for_err)?;
    let sha256 = sha256_hex(&bytes);
    let entry = VirtualEntry::Existing { bytes, sha256 };
    state.insert(rel.to_path_buf(), entry.clone());
    Ok(Some(entry))
}

fn apply_hunks(old_text: &str, hunks: &[FsPatchHunk], path: &str) -> Result<String, RpcError> {
    let lines: Vec<&str> = old_text.split_inclusive('\n').collect();
    let mut sorted_hunks: Vec<&FsPatchHunk> = hunks.iter().collect();
    sorted_hunks.sort_by_key(|h| h.old_start);

    let mut out = String::with_capacity(old_text.len());
    let mut cursor_line_0 = 0usize;

    for hunk in sorted_hunks {
        if hunk.old_start == 0 {
            return Err(patch_conflict(
                path,
                format!("Patch conflict: hunk oldStart must be >= 1 in {path}"),
            ));
        }
        let start_0 = (hunk.old_start - 1) as usize;
        if start_0 < cursor_line_0 {
            return Err(patch_conflict(
                path,
                format!(
                    "Patch conflict: overlapping hunks at line {} in {path}",
                    hunk.old_start
                ),
            ));
        }
        let old_count = hunk.old_lines as usize;
        let end_0 = start_0.saturating_add(old_count);
        if end_0 > lines.len() {
            let ctx =
                format_hunk_mismatch_context(&lines, hunk.old_start, old_count, &hunk.old_text);
            return Err(patch_conflict(
                path,
                format!(
                    "Patch conflict: hunk range {}..{} out of bounds (file has {} lines) in {path}{ctx}",
                    hunk.old_start,
                    end_0,
                    lines.len()
                ),
            ));
        }

        // Copy untouched lines before this hunk.
        for line in &lines[cursor_line_0..start_0] {
            out.push_str(line);
        }

        let slice: String = lines[start_0..end_0].concat();
        // Compare exact match, or tolerate trailing `\n` omitted in hunk.oldText/newText when
        // the underlying slice ends with `\n` (as in testdata/ipc/fs_patch.request.json).
        let slice_has_trailing_nl = slice.ends_with('\n');
        let (matched, append_nl) = if slice == hunk.old_text {
            (true, false)
        } else if slice_has_trailing_nl
            && !hunk.old_text.ends_with('\n')
            && slice.strip_suffix('\n') == Some(hunk.old_text.as_str())
        {
            (true, !hunk.new_text.ends_with('\n'))
        } else {
            (false, false)
        };

        if !matched {
            let ctx =
                format_hunk_mismatch_context(&lines, hunk.old_start, old_count, &hunk.old_text);
            return Err(patch_conflict(
                path,
                format!(
                    "Patch conflict: hunk context mismatch at line {} in {path}{ctx}",
                    hunk.old_start
                ),
            ));
        }

        out.push_str(&hunk.new_text);
        if append_nl && !hunk.new_text.is_empty() {
            out.push('\n');
        }
        cursor_line_0 = end_0;
    }

    for line in &lines[cursor_line_0..] {
        out.push_str(line);
    }
    Ok(out)
}

fn format_hunk_mismatch_context(
    lines: &[&str],
    old_start: u32,
    old_count: usize,
    old_text: &str,
) -> String {
    if lines.is_empty() {
        return " (file is empty)".to_string();
    }

    let mut msg = String::new();

    // Check whether old_text exists verbatim elsewhere in the file so the caller can adjust oldStart.
    let needle = old_text.trim_end_matches('\n');
    let needle_count = needle.split('\n').count();
    if !needle.is_empty() && needle_count > 0 && needle_count <= lines.len() {
        let mut found_line: Option<usize> = None;
        for idx in 0..=lines.len() - needle_count {
            let candidate: String = lines[idx..idx + needle_count].concat();
            if candidate == old_text || candidate.trim_end_matches('\n') == needle {
                found_line = Some(idx + 1);
                break;
            }
        }
        if let Some(ln) = found_line {
            msg.push_str(&format!(" (hint: exact oldText found at line {ln})"));
        }
    }

    let center_0 = (old_start as usize).saturating_sub(1).min(lines.len() - 1);
    let ctx_start_0 = center_0.saturating_sub(3);
    let ctx_end_0 = (center_0 + old_count.max(1) + 3)
        .min(lines.len())
        .min(ctx_start_0 + 14);

    msg.push_str(&format!(
        ". Nearby file lines {}..{}:\n",
        ctx_start_0 + 1,
        ctx_end_0
    ));
    const MAX_CTX_BYTES: usize = 1500;
    for (offset, raw_line) in lines[ctx_start_0..ctx_end_0].iter().enumerate() {
        let line_no = ctx_start_0 + offset + 1;
        let clean = raw_line.trim_end_matches(['\r', '\n']);
        let formatted = format!("{line_no:>4}: {clean}\n");
        if msg.len() + formatted.len() > MAX_CTX_BYTES {
            msg.push_str("  ... (truncated)\n");
            break;
        }
        msg.push_str(&formatted);
    }
    msg.trim_end_matches('\n').to_string()
}

enum RollbackAction {
    RestoreFile {
        rel: PathBuf,
        bytes: Vec<u8>,
        mode: Option<u32>,
    },
    RemoveFile {
        rel: PathBuf,
    },
    MoveBack {
        from_rel: PathBuf,
        to_rel: PathBuf,
        bytes: Vec<u8>,
    },
}

fn commit_mutations_atomically(
    root: &WorkspaceRoot,
    mutations: &[PlannedMutation],
) -> Result<(), RpcError> {
    let mut rollbacks: Vec<RollbackAction> = Vec::new();
    let mut created_dirs: Vec<PathBuf> = Vec::new();

    for mutation in mutations {
        let res = apply_one_mutation(root, mutation, &mut rollbacks, &mut created_dirs);
        if let Err(err) = res {
            rollback_all(root, &rollbacks, &created_dirs);
            return Err(err);
        }
    }
    Ok(())
}

fn apply_one_mutation(
    root: &WorkspaceRoot,
    mutation: &PlannedMutation,
    rollbacks: &mut Vec<RollbackAction>,
    created_dirs: &mut Vec<PathBuf>,
) -> Result<(), RpcError> {
    match mutation {
        PlannedMutation::WriteFile {
            rel,
            new_bytes,
            old_bytes,
            expected_old_sha256,
        } => {
            // Re-verify target containment and TOCTOU SHA-256 right before commit.
            let rel_str = path_to_slash(rel);
            let _ = root.resolve_write_target(&rel_str)?;
            let mut preserve_mode: Option<u32> = None;
            if let Some(exp_sha) = expected_old_sha256 {
                let f = root.open_existing_rw_beneath(rel, &rel_str)?;
                if let Ok(meta) = f.metadata() {
                    preserve_mode = Some(meta.mode() & 0o7777);
                }
                let current = read_bounded_regular_file(&f, &rel_str)?;
                if !sha256_hex(&current).eq_ignore_ascii_case(exp_sha) {
                    return Err(patch_conflict(
                        &rel_str,
                        format!("Patch conflict: concurrent modification detected on {rel_str}"),
                    ));
                }
            }

            if let Some(parent_rel) = rel.parent()
                && !parent_rel.as_os_str().is_empty()
                && parent_rel != Path::new(".")
            {
                ensure_parent_dirs(root, parent_rel, created_dirs)
                    .map_err(|e| patch_conflict(&rel_str, format!("create parent dirs: {e}")))?;
            }

            let (parent_fd, target_cstr) = root.open_parent_dir_beneath(rel, &rel_str)?;
            let noreplace = expected_old_sha256.is_none();
            write_atomic_beneath_dir_fd(
                &parent_fd,
                &target_cstr,
                new_bytes,
                preserve_mode,
                noreplace,
            )
            .map_err(|e| {
                if e.kind() == io::ErrorKind::AlreadyExists {
                    patch_conflict(
                        &rel_str,
                        format!("Patch conflict: create target appeared concurrently: {rel_str}"),
                    )
                } else {
                    patch_conflict(&rel_str, format!("atomic write failed: {e}"))
                }
            })?;

            if let Some(orig) = old_bytes {
                rollbacks.push(RollbackAction::RestoreFile {
                    rel: rel.clone(),
                    bytes: orig.clone(),
                    mode: preserve_mode,
                });
            } else {
                rollbacks.push(RollbackAction::RemoveFile { rel: rel.clone() });
            }
        }
        PlannedMutation::Rename {
            old_rel,
            new_rel,
            old_bytes,
            expected_old_sha256,
        } => {
            let old_str = path_to_slash(old_rel);
            let new_str = path_to_slash(new_rel);
            let _ = root.resolve_write_target(&old_str)?;
            let _ = root.resolve_write_target(&new_str)?;

            let f = root.open_existing_rw_beneath(old_rel, &old_str)?;
            let current = read_bounded_regular_file(&f, &old_str)?;
            if !sha256_hex(&current).eq_ignore_ascii_case(expected_old_sha256) {
                return Err(patch_conflict(
                    &old_str,
                    format!("Patch conflict: concurrent modification detected on {old_str}"),
                ));
            }

            if let Some(parent_rel) = new_rel.parent()
                && !parent_rel.as_os_str().is_empty()
                && parent_rel != Path::new(".")
            {
                ensure_parent_dirs(root, parent_rel, created_dirs)
                    .map_err(|e| patch_conflict(&new_str, format!("create parent dirs: {e}")))?;
            }

            let (old_parent_fd, old_cstr) = root.open_parent_dir_beneath(old_rel, &old_str)?;
            let (new_parent_fd, new_cstr) = root.open_parent_dir_beneath(new_rel, &new_str)?;
            let noreplace = old_rel != new_rel;
            rename_beneath_dir_fds(
                &old_parent_fd,
                &old_cstr,
                &new_parent_fd,
                &new_cstr,
                noreplace,
            )
            .map_err(|e| {
                if e.kind() == io::ErrorKind::AlreadyExists {
                    patch_conflict(
                        &new_str,
                        format!(
                            "Patch conflict: rename destination appeared concurrently: {new_str}"
                        ),
                    )
                } else {
                    patch_conflict(&old_str, format!("rename failed: {e}"))
                }
            })?;
            sync_fd(&new_parent_fd);
            sync_fd(&old_parent_fd);

            rollbacks.push(RollbackAction::MoveBack {
                from_rel: new_rel.clone(),
                to_rel: old_rel.clone(),
                bytes: old_bytes.clone(),
            });
        }
        PlannedMutation::Delete {
            rel,
            old_bytes,
            expected_old_sha256,
        } => {
            let rel_str = path_to_slash(rel);
            let _ = root.resolve_write_target(&rel_str)?;
            let f = root.open_existing_rw_beneath(rel, &rel_str)?;
            let preserve_mode = f.metadata().ok().map(|m| m.mode() & 0o7777);
            let current = read_bounded_regular_file(&f, &rel_str)?;
            if !sha256_hex(&current).eq_ignore_ascii_case(expected_old_sha256) {
                return Err(patch_conflict(
                    &rel_str,
                    format!("Patch conflict: concurrent modification detected on {rel_str}"),
                ));
            }

            let (parent_fd, target_cstr) = root.open_parent_dir_beneath(rel, &rel_str)?;
            // SAFETY: `parent_fd` is an open directory fd and `target_cstr` is NUL-terminated.
            let rc = unsafe { libc::unlinkat(parent_fd.as_raw_fd(), target_cstr.as_ptr(), 0) };
            if rc != 0 {
                return Err(patch_conflict(
                    &rel_str,
                    format!("delete failed: {}", io::Error::last_os_error()),
                ));
            }
            sync_fd(&parent_fd);

            rollbacks.push(RollbackAction::RestoreFile {
                rel: rel.clone(),
                bytes: old_bytes.clone(),
                mode: preserve_mode,
            });
        }
    }
    Ok(())
}

fn ensure_parent_dirs(
    root: &WorkspaceRoot,
    target_parent_rel: &Path,
    created_dirs: &mut Vec<PathBuf>,
) -> io::Result<()> {
    if is_git_rel_path(target_parent_rel) {
        return Err(io::Error::new(
            io::ErrorKind::PermissionDenied,
            "cannot create directory inside .git",
        ));
    }
    let mut cur_fd = root
        .open_dir_beneath(Path::new("."), ".")
        .map_err(|e| io::Error::new(io::ErrorKind::PermissionDenied, e.message))?;
    let mut cur_rel = PathBuf::new();

    for comp in target_parent_rel.components() {
        let Component::Normal(seg) = comp else {
            return Err(io::Error::new(
                io::ErrorKind::PermissionDenied,
                "invalid parent directory component",
            ));
        };
        if seg == ".git" {
            return Err(io::Error::new(
                io::ErrorKind::PermissionDenied,
                "cannot traverse or create .git parent directory",
            ));
        }
        cur_rel.push(seg);
        let c_seg = CString::new(seg.as_bytes())
            .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "NUL in directory name"))?;

        match openat_dir_nofollow(cur_fd.as_raw_fd(), &c_seg) {
            Ok(next_fd) => {
                cur_fd = next_fd;
            }
            Err(e) if e.kind() == io::ErrorKind::NotFound => {
                // SAFETY: `cur_fd` is a valid open directory fd and `c_seg` is NUL-terminated.
                let rc = unsafe { libc::mkdirat(cur_fd.as_raw_fd(), c_seg.as_ptr(), 0o755) };
                if rc != 0 {
                    let mk_err = io::Error::last_os_error();
                    if mk_err.kind() != io::ErrorKind::AlreadyExists {
                        return Err(mk_err);
                    }
                } else {
                    created_dirs.push(cur_rel.clone());
                    sync_fd(&cur_fd);
                }
                cur_fd = openat_dir_nofollow(cur_fd.as_raw_fd(), &c_seg)?;
            }
            Err(e)
                if matches!(
                    e.raw_os_error(),
                    Some(libc::ELOOP | libc::ENOTDIR | libc::EACCES | libc::EPERM)
                ) =>
            {
                return Err(io::Error::new(
                    io::ErrorKind::PermissionDenied,
                    format!("parent component is symlink or non-directory: {e}"),
                ));
            }
            Err(e) => return Err(e),
        }
    }
    Ok(())
}

fn write_atomic_beneath_dir_fd(
    parent_fd: &OwnedFd,
    target_cstr: &CString,
    bytes: &[u8],
    preserve_mode: Option<u32>,
    noreplace: bool,
) -> io::Result<()> {
    let seq = TMP_SEQ.fetch_add(1, Ordering::Relaxed);
    let tmp_name = format!(".vask-patch-tmp-{}-{seq}", std::process::id());
    let tmp_cstr = CString::new(tmp_name)
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "NUL in temp name"))?;
    let create_mode = preserve_mode.unwrap_or(0o644) as libc::mode_t;

    // SAFETY: `parent_fd` is an open directory fd and `tmp_cstr` is NUL-terminated.
    let tmp_fd = unsafe {
        libc::openat(
            parent_fd.as_raw_fd(),
            tmp_cstr.as_ptr(),
            libc::O_CREAT | libc::O_EXCL | libc::O_WRONLY | libc::O_NOFOLLOW | libc::O_CLOEXEC,
            create_mode,
        )
    };
    if tmp_fd < 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: `tmp_fd` was just opened by `openat`.
    let mut tmp_file = unsafe { File::from_raw_fd(tmp_fd) };

    let write_res = (|| -> io::Result<()> {
        tmp_file.write_all(bytes)?;
        if let Some(mode) = preserve_mode {
            tmp_file.set_permissions(fs::Permissions::from_mode(mode))?;
        }
        tmp_file.sync_all()?;
        drop(tmp_file);
        rename_beneath_dir_fds(parent_fd, &tmp_cstr, parent_fd, target_cstr, noreplace)?;
        sync_fd(parent_fd);
        Ok(())
    })();

    if write_res.is_err() {
        // SAFETY: `parent_fd` and `tmp_cstr` are valid.
        unsafe {
            let _ = libc::unlinkat(parent_fd.as_raw_fd(), tmp_cstr.as_ptr(), 0);
        }
    }
    write_res
}

fn rename_beneath_dir_fds(
    old_dir_fd: &OwnedFd,
    old_name: &CString,
    new_dir_fd: &OwnedFd,
    new_name: &CString,
    noreplace: bool,
) -> io::Result<()> {
    let flags: libc::c_uint = if noreplace { libc::RENAME_NOREPLACE } else { 0 };
    // SAFETY: `renameat2` is a standard Linux syscall operating on valid dir FDs and NUL-terminated names.
    let rc = unsafe {
        libc::renameat2(
            old_dir_fd.as_raw_fd(),
            old_name.as_ptr(),
            new_dir_fd.as_raw_fd(),
            new_name.as_ptr(),
            flags,
        )
    };
    if rc == 0 {
        return Ok(());
    }
    let err = io::Error::last_os_error();
    if err.raw_os_error() == Some(libc::ENOSYS) {
        if noreplace {
            let mut st = std::mem::MaybeUninit::<libc::stat>::uninit();
            // SAFETY: Probes target existence without following symlinks before fallback renameat.
            let stat_rc = unsafe {
                libc::fstatat(
                    new_dir_fd.as_raw_fd(),
                    new_name.as_ptr(),
                    st.as_mut_ptr(),
                    libc::AT_SYMLINK_NOFOLLOW,
                )
            };
            if stat_rc == 0 {
                return Err(io::Error::from(io::ErrorKind::AlreadyExists));
            }
        }
        // SAFETY: Valid dir FDs and NUL-terminated filenames.
        let r2 = unsafe {
            libc::renameat(
                old_dir_fd.as_raw_fd(),
                old_name.as_ptr(),
                new_dir_fd.as_raw_fd(),
                new_name.as_ptr(),
            )
        };
        if r2 == 0 {
            return Ok(());
        }
        return Err(io::Error::last_os_error());
    }
    Err(err)
}

fn sync_fd(dir_fd: &OwnedFd) {
    // SAFETY: `fsync` on a valid open directory FD flushes directory entries.
    unsafe {
        let _ = libc::fsync(dir_fd.as_raw_fd());
    }
}

fn rollback_all(root: &WorkspaceRoot, rollbacks: &[RollbackAction], created_dirs: &[PathBuf]) {
    for action in rollbacks.iter().rev() {
        match action {
            RollbackAction::RestoreFile { rel, bytes, mode } => {
                let rel_str = path_to_slash(rel);
                if root.resolve_write_target(&rel_str).is_ok()
                    && let Ok((parent_fd, target_cstr)) =
                        root.open_parent_dir_beneath(rel, &rel_str)
                {
                    let _ =
                        write_atomic_beneath_dir_fd(&parent_fd, &target_cstr, bytes, *mode, false);
                }
            }
            RollbackAction::RemoveFile { rel } => {
                let rel_str = path_to_slash(rel);
                if root.resolve_write_target(&rel_str).is_ok()
                    && let Ok((parent_fd, target_cstr)) =
                        root.open_parent_dir_beneath(rel, &rel_str)
                {
                    // SAFETY: `parent_fd` is an open directory fd and `target_cstr` is NUL-terminated.
                    unsafe {
                        let _ = libc::unlinkat(parent_fd.as_raw_fd(), target_cstr.as_ptr(), 0);
                    }
                    sync_fd(&parent_fd);
                }
            }
            RollbackAction::MoveBack {
                from_rel,
                to_rel,
                bytes,
            } => {
                let from_str = path_to_slash(from_rel);
                let to_str = path_to_slash(to_rel);
                if root.resolve_write_target(&from_str).is_ok()
                    && root.resolve_write_target(&to_str).is_ok()
                    && let Ok((from_parent_fd, from_cstr)) =
                        root.open_parent_dir_beneath(from_rel, &from_str)
                    && let Ok((to_parent_fd, to_cstr)) =
                        root.open_parent_dir_beneath(to_rel, &to_str)
                {
                    if rename_beneath_dir_fds(
                        &from_parent_fd,
                        &from_cstr,
                        &to_parent_fd,
                        &to_cstr,
                        false,
                    )
                    .is_err()
                    {
                        let _ = write_atomic_beneath_dir_fd(
                            &to_parent_fd,
                            &to_cstr,
                            bytes,
                            None,
                            false,
                        );
                        // SAFETY: `from_parent_fd` is an open directory fd and `from_cstr` is NUL-terminated.
                        unsafe {
                            let _ =
                                libc::unlinkat(from_parent_fd.as_raw_fd(), from_cstr.as_ptr(), 0);
                        }
                    }
                    sync_fd(&to_parent_fd);
                    sync_fd(&from_parent_fd);
                }
            }
        }
    }
    for dir_rel in created_dirs.iter().rev() {
        let dir_str = path_to_slash(dir_rel);
        if !is_git_rel_path(dir_rel)
            && let Ok((parent_fd, dir_cstr)) = root.open_parent_dir_beneath(dir_rel, &dir_str)
        {
            // SAFETY: `parent_fd` is an open directory fd and `dir_cstr` is NUL-terminated.
            unsafe {
                let _ =
                    libc::unlinkat(parent_fd.as_raw_fd(), dir_cstr.as_ptr(), libc::AT_REMOVEDIR);
            }
        }
    }
}

fn patch_conflict(path: &str, message: impl Into<String>) -> RpcError {
    RpcError::with_data(
        CODE_PATCH_CONFLICT,
        message,
        json!({
            "errorName": ERR_NAME_PATCH_CONFLICT,
            "path": path,
        }),
    )
}

pub fn validate_exec_cwd(
    root: &WorkspaceRoot,
    cwd: &str,
    allow_git_write: bool,
    profile: SandboxProfile,
) -> Result<PathBuf, RpcError> {
    let resolved = root.resolve_existing(cwd, true)?;
    if !allow_git_write
        && profile != SandboxProfile::UnrestrictedHost
        && is_git_rel_path(&resolved.rel)
    {
        return Err(path_denied(
            cwd,
            "exec.run cwd inside .git is denied when allowGitWrite is false",
        ));
    }
    let meta = fs::metadata(&resolved.canonical_abs)
        .map_err(|e| path_denied(cwd, format!("cannot stat cwd: {e}")))?;
    if !meta.is_dir() {
        return Err(path_denied(cwd, "cwd must be a directory"));
    }
    Ok(resolved.canonical_abs)
}
