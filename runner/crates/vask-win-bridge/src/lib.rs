//! `vask-win-bridge` — WSL2-to-Windows Desktop GUI & UI Automation MCP stdio bridge.

pub mod backend;
#[cfg(windows)]
pub mod backend_win;
pub mod png;
pub mod policy;
pub mod protocol;
pub mod server;
pub mod tree;
