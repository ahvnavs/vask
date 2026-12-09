use std::process::Command;

fn main() {
    println!("cargo:rerun-if-env-changed=VASK_GIT_COMMIT");
    println!("cargo:rerun-if-changed=../../../.git/HEAD");

    let commit = std::env::var("VASK_GIT_COMMIT")
        .ok()
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty())
        .or_else(resolve_git_describe)
        .unwrap_or_else(|| "dev".to_string());

    println!("cargo:rustc-env=VASK_GIT_COMMIT={commit}");
}

fn resolve_git_describe() -> Option<String> {
    let output = Command::new("git")
        .args(["describe", "--tags", "--always", "--dirty"])
        .output()
        .ok()?;
    if !output.status.success() {
        return None;
    }
    let val = String::from_utf8(output.stdout).ok()?.trim().to_string();
    if val.is_empty() {
        return None;
    }
    Some(val)
}
