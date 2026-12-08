//! Platform-agnostic desktop automation backend trait.

use crate::policy::ProcessPolicy;
use crate::tree::{CachedElement, Rect, TreeLimits, UiNode};
use serde::{Deserialize, Serialize};
use std::fmt;

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct WindowInfo {
    pub hwnd: u64,
    pub title: String,
    pub process_name: String,
    pub pid: u32,
    pub minimized: bool,
    pub bounds: Rect,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct InspectTreeData {
    pub root: UiNode,
    pub node_count: usize,
    pub truncated: bool,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CapturedImage {
    pub width: u32,
    pub height: u32,
    pub rgba: Vec<u8>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum MouseButton {
    Left,
    Right,
    Middle,
}

impl MouseButton {
    pub fn parse(raw: Option<&str>) -> Result<Self, String> {
        match raw.unwrap_or("left").trim().to_ascii_lowercase().as_str() {
            "" | "left" => Ok(Self::Left),
            "right" => Ok(Self::Right),
            "middle" => Ok(Self::Middle),
            other => Err(format!(
                "invalid mouse button {other:?} (expected left, right, or middle)"
            )),
        }
    }

    pub fn as_str(self) -> &'static str {
        match self {
            Self::Left => "left",
            Self::Right => "right",
            Self::Middle => "middle",
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ClickOutcome {
    pub method: String,
    pub screen_x: i32,
    pub screen_y: i32,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct TypeOutcome {
    pub chars_typed: usize,
    pub keys_sent: usize,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum BridgeError {
    NotFound(String),
    PermissionDenied(String),
    InvalidInput(String),
    PlatformError(String),
}

impl fmt::Display for BridgeError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::NotFound(m)
            | Self::PermissionDenied(m)
            | Self::InvalidInput(m)
            | Self::PlatformError(m) => f.write_str(m),
        }
    }
}

pub trait DesktopBackend {
    fn list_windows(&self, include_minimized: bool) -> Result<Vec<WindowInfo>, BridgeError>;
    fn get_window_info(&self, hwnd: u64) -> Result<WindowInfo, BridgeError>;
    fn inspect_tree(
        &self,
        hwnd: u64,
        limits: TreeLimits,
        policy: &ProcessPolicy,
    ) -> Result<InspectTreeData, BridgeError>;
    fn capture_window_rgba(&self, hwnd: u64) -> Result<CapturedImage, BridgeError>;
    fn focus_window(&self, hwnd: u64) -> Result<(), BridgeError>;
    fn click_element(
        &self,
        hwnd: u64,
        element: &CachedElement,
        button: MouseButton,
        double_click: bool,
        policy: &ProcessPolicy,
    ) -> Result<ClickOutcome, BridgeError>;
    fn click_point(
        &self,
        hwnd: u64,
        screen_x: i32,
        screen_y: i32,
        button: MouseButton,
        double_click: bool,
        policy: &ProcessPolicy,
    ) -> Result<ClickOutcome, BridgeError>;
    fn type_text(
        &self,
        hwnd: u64,
        text: Option<&str>,
        keys: &[String],
    ) -> Result<TypeOutcome, BridgeError>;
}

#[cfg(windows)]
pub type PlatformBackend = crate::backend_win::WindowsBackend;

#[cfg(windows)]
pub fn platform_backend() -> PlatformBackend {
    crate::backend_win::WindowsBackend
}

#[cfg(windows)]
pub fn init_dpi_awareness() {
    crate::backend_win::init_dpi_awareness();
}

#[cfg(not(windows))]
pub fn init_dpi_awareness() {}

#[cfg(not(windows))]
pub type PlatformBackend = UnsupportedBackend;

#[cfg(not(windows))]
pub fn platform_backend() -> PlatformBackend {
    UnsupportedBackend
}

#[cfg(not(windows))]
pub struct UnsupportedBackend;

#[cfg(not(windows))]
impl DesktopBackend for UnsupportedBackend {
    fn list_windows(&self, _include_minimized: bool) -> Result<Vec<WindowInfo>, BridgeError> {
        Err(BridgeError::PlatformError(
            "Windows GUI automation is only available when running vask-win-bridge.exe on Windows"
                .to_string(),
        ))
    }

    fn get_window_info(&self, _hwnd: u64) -> Result<WindowInfo, BridgeError> {
        Err(BridgeError::PlatformError(
            "Windows GUI automation is only available when running vask-win-bridge.exe on Windows"
                .to_string(),
        ))
    }

    fn inspect_tree(
        &self,
        _hwnd: u64,
        _limits: TreeLimits,
        _policy: &ProcessPolicy,
    ) -> Result<InspectTreeData, BridgeError> {
        Err(BridgeError::PlatformError(
            "Windows GUI automation is only available when running vask-win-bridge.exe on Windows"
                .to_string(),
        ))
    }

    fn capture_window_rgba(&self, _hwnd: u64) -> Result<CapturedImage, BridgeError> {
        Err(BridgeError::PlatformError(
            "Windows GUI automation is only available when running vask-win-bridge.exe on Windows"
                .to_string(),
        ))
    }

    fn focus_window(&self, _hwnd: u64) -> Result<(), BridgeError> {
        Err(BridgeError::PlatformError(
            "Windows GUI automation is only available when running vask-win-bridge.exe on Windows"
                .to_string(),
        ))
    }

    fn click_element(
        &self,
        _hwnd: u64,
        _element: &CachedElement,
        _button: MouseButton,
        _double_click: bool,
        _policy: &ProcessPolicy,
    ) -> Result<ClickOutcome, BridgeError> {
        Err(BridgeError::PlatformError(
            "Windows GUI automation is only available when running vask-win-bridge.exe on Windows"
                .to_string(),
        ))
    }

    fn click_point(
        &self,
        _hwnd: u64,
        _screen_x: i32,
        _screen_y: i32,
        _button: MouseButton,
        _double_click: bool,
        _policy: &ProcessPolicy,
    ) -> Result<ClickOutcome, BridgeError> {
        Err(BridgeError::PlatformError(
            "Windows GUI automation is only available when running vask-win-bridge.exe on Windows"
                .to_string(),
        ))
    }

    fn type_text(
        &self,
        _hwnd: u64,
        _text: Option<&str>,
        _keys: &[String],
    ) -> Result<TypeOutcome, BridgeError> {
        Err(BridgeError::PlatformError(
            "Windows GUI automation is only available when running vask-win-bridge.exe on Windows"
                .to_string(),
        ))
    }
}
