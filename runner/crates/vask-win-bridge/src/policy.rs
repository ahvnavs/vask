//! Host-escape blocklist, optional process allowlist, and key-combo safety policy.

use std::collections::HashSet;
use std::fmt;

/// Hardcoded Windows shell, elevation, system-admin, and credential-manager processes
/// that `vask-win-bridge` must NEVER inspect, screenshot, focus, click, or type into.
pub const HARDCODED_BLOCKED_PROCESSES: &[&str] = &[
    "windowsterminal.exe",
    "wt.exe",
    "openconsole.exe",
    "cmd.exe",
    "powershell.exe",
    "pwsh.exe",
    "wsl.exe",
    "wslg.exe",
    "bash.exe",
    "conhost.exe",
    "consent.exe",
    "credentialuibroker.exe",
    "runas.exe",
    "taskmgr.exe",
    "regedit.exe",
    "mmc.exe",
    "explorer.exe",
    "mstsc.exe",
    "1password.exe",
    "bitwarden.exe",
    "keepassxc.exe",
    "keepass.exe",
];

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum PolicyDenial {
    UnknownProcess,
    Blocklisted(String),
    NotAllowlisted(String),
}

impl fmt::Display for PolicyDenial {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::UnknownProcess => write!(
                f,
                "access denied: unable to verify target window process identity (fail-closed)"
            ),
            Self::Blocklisted(proc_name) => write!(
                f,
                "access denied: process {proc_name:?} is on the hardcoded host-escape blocklist"
            ),
            Self::NotAllowlisted(proc_name) => write!(
                f,
                "access denied: process {proc_name:?} is not in --allow-processes allowlist"
            ),
        }
    }
}

/// Normalizes a raw Windows process path or image name to a lowercase executable basename.
pub fn normalize_process_name(raw: &str) -> String {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return String::new();
    }
    let base = trimmed
        .rsplit(['\\', '/'])
        .next()
        .unwrap_or(trimmed)
        .trim()
        .to_ascii_lowercase();
    if base.is_empty() {
        return String::new();
    }
    if base.contains('.') {
        base
    } else {
        format!("{base}.exe")
    }
}

/// Returns true if the process name matches the hardcoded host-escape blocklist.
pub fn is_blocklisted_process(process_name: &str) -> bool {
    let norm = normalize_process_name(process_name);
    if norm.is_empty() {
        return true;
    }
    HARDCODED_BLOCKED_PROCESSES.contains(&norm.as_str())
}

#[derive(Debug, Clone, Default)]
pub struct ProcessPolicy {
    allowlist: Option<HashSet<String>>,
}

impl ProcessPolicy {
    /// Builds a process policy from an optional comma-separated `--allow-processes` flag.
    /// When `Some(...)` is provided with empty/whitespace entries, it fails closed (allows nothing).
    pub fn from_allowlist_csv(csv: Option<&str>) -> Self {
        let Some(raw) = csv else {
            return Self { allowlist: None };
        };
        let mut set = HashSet::new();
        for part in raw.split(',') {
            let norm = normalize_process_name(part);
            if !norm.is_empty() {
                set.insert(norm);
            }
        }
        Self {
            allowlist: Some(set),
        }
    }

    pub fn has_allowlist(&self) -> bool {
        self.allowlist.is_some()
    }

    /// Evaluates whether a window belonging to `process_name` may be accessed.
    /// The hardcoded blocklist always takes unconditional precedence over any allowlist.
    pub fn check_process(&self, process_name: &str) -> Result<(), PolicyDenial> {
        let norm = normalize_process_name(process_name);
        if norm.is_empty() || norm == "unknown.exe" {
            return Err(PolicyDenial::UnknownProcess);
        }
        if HARDCODED_BLOCKED_PROCESSES.contains(&norm.as_str()) {
            return Err(PolicyDenial::Blocklisted(norm));
        }
        if let Some(allowed) = &self.allowlist
            && !allowed.contains(&norm)
        {
            return Err(PolicyDenial::NotAllowlisted(norm));
        }
        Ok(())
    }
}

/// Validates a requested key-chord sequence for `win_type` so prompt injection
/// cannot trigger Windows shell/elevation escape shortcuts (e.g. Win+R, Ctrl+Shift+Esc).
pub fn validate_key_combo(keys: &[String]) -> Result<(), String> {
    if keys.len() > 16 {
        return Err("keys array exceeds maximum length of 16".to_string());
    }
    for raw in keys {
        let lower = raw.trim().to_ascii_lowercase();
        if lower.is_empty() {
            return Err("key entry must not be empty".to_string());
        }
        let parts: Vec<&str> = lower
            .split('+')
            .map(str::trim)
            .filter(|p| !p.is_empty())
            .collect();
        if parts.is_empty() {
            return Err(format!("invalid key entry {raw:?}"));
        }
        for part in &parts {
            if matches!(
                *part,
                "win" | "lwin" | "rwin" | "super" | "meta" | "cmd" | "windows"
            ) {
                return Err(format!(
                    "key {raw:?} denied: Windows/Super modifier keys are blocked"
                ));
            }
        }
        let has_ctrl = parts.iter().any(|p| matches!(*p, "ctrl" | "control"));
        let has_alt = parts.iter().any(|p| matches!(*p, "alt" | "menu"));
        let has_shift = parts.contains(&"shift");
        let has_del = parts.iter().any(|p| matches!(*p, "del" | "delete"));
        let has_esc = parts.iter().any(|p| matches!(*p, "esc" | "escape"));
        let has_tab = parts.contains(&"tab");
        let has_space = parts.contains(&"space");
        let has_f4 = parts.contains(&"f4");
        let has_f10 = parts.contains(&"f10");

        if has_ctrl && has_alt && has_del {
            return Err("Ctrl+Alt+Delete is blocked".to_string());
        }
        if has_ctrl && has_shift && has_esc {
            return Err("Ctrl+Shift+Escape (Task Manager shortcut) is blocked".to_string());
        }
        if has_ctrl && has_esc {
            return Err("Ctrl+Escape (Start Menu shortcut) is blocked".to_string());
        }
        if has_alt && has_esc {
            return Err("Alt+Escape (window switch shortcut) is blocked".to_string());
        }
        if has_alt && has_tab {
            return Err("Alt+Tab window switching is blocked".to_string());
        }
        if has_alt && has_space {
            return Err("Alt+Space (system menu shortcut) is blocked".to_string());
        }
        if has_alt && has_f4 {
            return Err("Alt+F4 (window close shortcut) is blocked".to_string());
        }
        if has_shift && has_f10 {
            return Err("Shift+F10 (context menu shortcut) is blocked".to_string());
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn blocklist_covers_required_processes_and_case_path_variants() {
        let policy = ProcessPolicy::from_allowlist_csv(None);
        for proc_name in [
            "WindowsTerminal.exe",
            "wt.exe",
            "OpenConsole.exe",
            "cmd.exe",
            "powershell.exe",
            "pwsh.exe",
            "wsl.exe",
            "wslg.exe",
            "bash.exe",
            "conhost.exe",
            "consent.exe",
            "CredentialUIBroker.exe",
            "runas.exe",
            "Taskmgr.exe",
            "regedit.exe",
            "mmc.exe",
            "explorer.exe",
            "mstsc.exe",
            "1Password.exe",
            "Bitwarden.exe",
            "KeePassXC.exe",
            "KeePass.exe",
            "POWERSHELL.EXE",
            "C:\\Windows\\System32\\WindowsPowerShell\\v1.0\\powershell.exe",
            "C:\\Windows\\System32\\cmd.exe",
            "credentialuibroker",
        ] {
            assert!(
                matches!(
                    policy.check_process(proc_name),
                    Err(PolicyDenial::Blocklisted(_))
                ),
                "expected {proc_name} to be blocklisted"
            );
        }

        assert!(policy.check_process("notepad.exe").is_ok());
        assert!(matches!(
            policy.check_process(""),
            Err(PolicyDenial::UnknownProcess)
        ));
    }

    #[test]
    fn allowlist_filters_non_listed_but_never_overrides_blocklist() {
        let policy = ProcessPolicy::from_allowlist_csv(Some("notepad.exe, powershell.exe, calc"));
        assert!(policy.check_process("Notepad.exe").is_ok());
        assert!(
            policy
                .check_process("C:\\Windows\\System32\\calc.exe")
                .is_ok()
        );
        assert!(matches!(
            policy.check_process("chrome.exe"),
            Err(PolicyDenial::NotAllowlisted(_))
        ));
        assert!(matches!(
            policy.check_process("powershell.exe"),
            Err(PolicyDenial::Blocklisted(_))
        ));
    }

    #[test]
    fn empty_allowlist_csv_fails_closed() {
        let policy = ProcessPolicy::from_allowlist_csv(Some(" ,  "));
        assert!(policy.has_allowlist());
        assert!(matches!(
            policy.check_process("notepad.exe"),
            Err(PolicyDenial::NotAllowlisted(_))
        ));
    }

    #[test]
    fn key_combo_blocks_shell_escape_chords() {
        assert!(validate_key_combo(&["Enter".into()]).is_ok());
        assert!(validate_key_combo(&["Ctrl+C".into(), "Tab".into()]).is_ok());
        assert!(validate_key_combo(&["Win+R".into()]).is_err());
        assert!(validate_key_combo(&["Ctrl+Shift+Esc".into()]).is_err());
        assert!(validate_key_combo(&["Ctrl+Esc".into()]).is_err());
        assert!(validate_key_combo(&["Alt+Esc".into()]).is_err());
        assert!(validate_key_combo(&["Alt+Tab".into()]).is_err());
        assert!(validate_key_combo(&["Alt+Space".into()]).is_err());
        assert!(validate_key_combo(&["Alt+F4".into()]).is_err());
        assert!(validate_key_combo(&["Shift+F10".into()]).is_err());
        assert!(validate_key_combo(&["Ctrl+Alt+Delete".into()]).is_err());
    }
}
