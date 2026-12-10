use std::process::Command;

#[test]
fn help_prints_usage_without_starting_mcp() {
    for flag in ["-h", "--help"] {
        let result = Command::new(env!("CARGO_BIN_EXE_vask-win-bridge"))
            .arg(flag)
            .output()
            .unwrap();
        assert!(result.status.success());
        assert!(String::from_utf8_lossy(&result.stdout).contains("Usage: vask-win-bridge"));
    }
}
