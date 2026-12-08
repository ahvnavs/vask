//! Native Win32 + UI Automation + GDI backend compiled only on Windows targets.

use crate::backend::{
    BridgeError, CapturedImage, ClickOutcome, DesktopBackend, InspectTreeData, MouseButton,
    TypeOutcome, WindowInfo,
};
use crate::policy::ProcessPolicy;
use crate::tree::{CachedElement, Rect, TreeLimits, UiNode, format_element_id};
use std::ffi::c_void;
use std::mem::{size_of, zeroed};
use windows::Win32::Foundation::{CloseHandle, HANDLE, HWND, LPARAM, POINT, RECT};
use windows::Win32::Graphics::Dwm::{DWMWA_EXTENDED_FRAME_BOUNDS, DwmGetWindowAttribute};
use windows::Win32::Graphics::Gdi::{
    BI_RGB, BITMAPINFO, BITMAPINFOHEADER, CreateCompatibleBitmap, CreateCompatibleDC,
    DIB_RGB_COLORS, DeleteDC, DeleteObject, GetDIBits, GetWindowDC, HDC, HGDIOBJ, ReleaseDC,
    SelectObject,
};
use windows::Win32::Storage::Xps::{PRINT_WINDOW_FLAGS, PrintWindow};
use windows::Win32::System::Com::{
    CLSCTX_INPROC_SERVER, COINIT_MULTITHREADED, CoCreateInstance, CoInitializeEx, CoUninitialize,
};
use windows::Win32::System::Threading::{
    OpenProcess, PROCESS_NAME_WIN32, PROCESS_QUERY_LIMITED_INFORMATION, QueryFullProcessImageNameW,
};
use windows::Win32::UI::Accessibility::{
    CUIAutomation, IUIAutomation, IUIAutomationElement, IUIAutomationInvokePattern,
    IUIAutomationTreeWalker, IUIAutomationValuePattern, UIA_ButtonControlTypeId,
    UIA_CONTROLTYPE_ID, UIA_CheckBoxControlTypeId, UIA_ComboBoxControlTypeId,
    UIA_DocumentControlTypeId, UIA_EditControlTypeId, UIA_InvokePatternId, UIA_ListControlTypeId,
    UIA_ListItemControlTypeId, UIA_MenuBarControlTypeId, UIA_MenuControlTypeId,
    UIA_MenuItemControlTypeId, UIA_PaneControlTypeId, UIA_RadioButtonControlTypeId,
    UIA_ScrollBarControlTypeId, UIA_StatusBarControlTypeId, UIA_TabControlTypeId,
    UIA_TabItemControlTypeId, UIA_TableControlTypeId, UIA_TextControlTypeId,
    UIA_TitleBarControlTypeId, UIA_ToolBarControlTypeId, UIA_TreeControlTypeId,
    UIA_TreeItemControlTypeId, UIA_ValuePatternId, UIA_WindowControlTypeId,
};
use windows::Win32::UI::HiDpi::{
    DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2, SetProcessDpiAwarenessContext,
};
use windows::Win32::UI::Input::KeyboardAndMouse::{
    INPUT, INPUT_0, INPUT_KEYBOARD, INPUT_MOUSE, KEYBDINPUT, KEYEVENTF_KEYUP, KEYEVENTF_UNICODE,
    MOUSEEVENTF_ABSOLUTE, MOUSEEVENTF_LEFTDOWN, MOUSEEVENTF_LEFTUP, MOUSEEVENTF_MIDDLEDOWN,
    MOUSEEVENTF_MIDDLEUP, MOUSEEVENTF_MOVE, MOUSEEVENTF_RIGHTDOWN, MOUSEEVENTF_RIGHTUP,
    MOUSEEVENTF_VIRTUALDESK, MOUSEINPUT, SendInput, VIRTUAL_KEY, VK_BACK, VK_CONTROL, VK_DELETE,
    VK_DOWN, VK_END, VK_ESCAPE, VK_F1, VK_F2, VK_F3, VK_F4, VK_F5, VK_F6, VK_F7, VK_F8, VK_F9,
    VK_F10, VK_F11, VK_F12, VK_HOME, VK_LEFT, VK_MENU, VK_NEXT, VK_PRIOR, VK_RETURN, VK_RIGHT,
    VK_SHIFT, VK_SPACE, VK_TAB, VK_UP,
};
use windows::Win32::UI::WindowsAndMessaging::{
    EnumWindows, GA_ROOT, GetAncestor, GetForegroundWindow, GetSystemMetrics, GetWindowRect,
    GetWindowTextLengthW, GetWindowTextW, GetWindowThreadProcessId, IsIconic, IsWindow,
    IsWindowVisible, SM_CXVIRTUALSCREEN, SM_CYVIRTUALSCREEN, SM_XVIRTUALSCREEN, SM_YVIRTUALSCREEN,
    SW_RESTORE, SetForegroundWindow, ShowWindow, WindowFromPoint,
};
use windows::core::{BOOL, PWSTR};

const MAX_CAPTURE_DIM: u32 = 16_384;
const MAX_CAPTURE_BYTES: usize = 128 * 1024 * 1024;

pub fn init_dpi_awareness() {
    // SAFETY: Process-wide per-monitor DPI awareness initialization at startup.
    let _ = unsafe { SetProcessDpiAwarenessContext(DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2) };
}

pub struct WindowsBackend;

struct OwnedHandle(HANDLE);
impl Drop for OwnedHandle {
    fn drop(&mut self) {
        if !self.0.is_invalid() {
            // SAFETY: `self.0` is an owned Win32 handle opened by `OpenProcess`.
            let _ = unsafe { CloseHandle(self.0) };
        }
    }
}

struct ComGuard {
    should_uninit: bool,
}
impl ComGuard {
    fn init_multithreaded() -> Result<Self, BridgeError> {
        // SAFETY: Standard per-call COM initialization on current thread.
        let hr = unsafe { CoInitializeEx(None, COINIT_MULTITHREADED) };
        // RPC_E_CHANGED_MODE (0x80010106) means COM is already initialized in another apartment.
        const RPC_E_CHANGED_MODE: i32 = -2147417850;
        if hr.is_ok() {
            Ok(Self {
                should_uninit: true,
            })
        } else if hr.0 == RPC_E_CHANGED_MODE {
            Ok(Self {
                should_uninit: false,
            })
        } else {
            Err(BridgeError::PlatformError(format!(
                "CoInitializeEx failed: 0x{:08x}",
                hr.0
            )))
        }
    }
}
impl Drop for ComGuard {
    fn drop(&mut self) {
        if self.should_uninit {
            // SAFETY: Matches successful `CoInitializeEx` on this thread.
            unsafe { CoUninitialize() };
        }
    }
}

struct WindowDcGuard {
    hwnd: HWND,
    hdc: HDC,
}
impl Drop for WindowDcGuard {
    fn drop(&mut self) {
        if !self.hdc.is_invalid() {
            // SAFETY: Releases DC acquired via `GetWindowDC(Some(self.hwnd))`.
            unsafe { ReleaseDC(Some(self.hwnd), self.hdc) };
        }
    }
}

struct MemDcGuard(HDC);
impl Drop for MemDcGuard {
    fn drop(&mut self) {
        if !self.0.is_invalid() {
            // SAFETY: Deletes memory DC created via `CreateCompatibleDC`.
            let _ = unsafe { DeleteDC(self.0) };
        }
    }
}

struct GdiObjGuard(HGDIOBJ);
impl Drop for GdiObjGuard {
    fn drop(&mut self) {
        if !self.0.is_invalid() {
            // SAFETY: Deletes GDI bitmap created via `CreateCompatibleBitmap`.
            let _ = unsafe { DeleteObject(self.0) };
        }
    }
}

struct SelectedObjGuard {
    hdc: HDC,
    prev: HGDIOBJ,
}
impl Drop for SelectedObjGuard {
    fn drop(&mut self) {
        if !self.hdc.is_invalid() && !self.prev.is_invalid() {
            // SAFETY: Restores previous GDI object selection before bitmap deletion.
            unsafe { SelectObject(self.hdc, self.prev) };
        }
    }
}

fn hwnd_from_u64(raw: u64) -> Result<HWND, BridgeError> {
    if raw == 0 {
        return Err(BridgeError::InvalidInput(
            "hwnd must be non-zero".to_string(),
        ));
    }
    let ptr_val = usize::try_from(raw).map_err(|_| {
        BridgeError::InvalidInput(format!("hwnd 0x{raw:x} exceeds platform pointer width"))
    })?;
    let hwnd = HWND(ptr_val as *mut c_void);
    // SAFETY: `IsWindow` safely validates whether an HWND currently refers to a live window.
    if !unsafe { IsWindow(Some(hwnd)) }.as_bool() {
        return Err(BridgeError::NotFound(format!(
            "window 0x{raw:x} does not exist"
        )));
    }
    Ok(hwnd)
}

fn query_window_info(hwnd: HWND) -> Result<WindowInfo, BridgeError> {
    // SAFETY: `GetWindowTextLengthW` queries the title length of a validated HWND.
    let len = unsafe { GetWindowTextLengthW(hwnd) };
    let title = if len > 0 {
        let mut buf = vec![0u16; (len as usize) + 1];
        // SAFETY: `buf` has space for `len + 1` UTF-16 code units.
        let copied = unsafe { GetWindowTextW(hwnd, &mut buf) };
        String::from_utf16_lossy(&buf[..copied.max(0) as usize])
    } else {
        String::new()
    };

    let mut pid: u32 = 0;
    // SAFETY: `GetWindowThreadProcessId` writes the owning PID to `&mut pid`.
    unsafe { GetWindowThreadProcessId(hwnd, Some(&mut pid)) };
    let process_name = if pid != 0 {
        query_process_name(pid).unwrap_or_default()
    } else {
        String::new()
    };

    // SAFETY: `IsIconic` checks minimized state on a valid HWND.
    let minimized = unsafe { IsIconic(hwnd) }.as_bool();
    let bounds = query_window_rect(hwnd)?;

    Ok(WindowInfo {
        hwnd: hwnd.0 as usize as u64,
        title,
        process_name,
        pid,
        minimized,
        bounds,
    })
}

fn query_process_name(pid: u32) -> Option<String> {
    // SAFETY: Requests limited query rights only (no VM read/write or handle duplication).
    let handle = unsafe { OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, false, pid) }.ok()?;
    let guard = OwnedHandle(handle);
    let mut buf = vec![0u16; 1024];
    let mut size = buf.len() as u32;
    // SAFETY: `buf` is a valid mutable UTF-16 buffer of `size` elements.
    unsafe {
        QueryFullProcessImageNameW(
            guard.0,
            PROCESS_NAME_WIN32,
            PWSTR(buf.as_mut_ptr()),
            &mut size,
        )
    }
    .ok()?;
    Some(String::from_utf16_lossy(&buf[..size as usize]))
}

fn query_window_rect(hwnd: HWND) -> Result<Rect, BridgeError> {
    let mut rect = RECT::default();
    // SAFETY: Queries extended frame bounds when DWM is active; falls back to `GetWindowRect`.
    let dwm_ok = unsafe {
        DwmGetWindowAttribute(
            hwnd,
            DWMWA_EXTENDED_FRAME_BOUNDS,
            &mut rect as *mut RECT as *mut c_void,
            size_of::<RECT>() as u32,
        )
    }
    .is_ok();
    if !dwm_ok {
        // SAFETY: `rect` is a stack-allocated `RECT`.
        unsafe { GetWindowRect(hwnd, &mut rect) }
            .map_err(|e| BridgeError::PlatformError(format!("GetWindowRect failed: {e}")))?;
    }
    Ok(Rect {
        x: rect.left,
        y: rect.top,
        width: rect.right.saturating_sub(rect.left),
        height: rect.bottom.saturating_sub(rect.top),
    })
}

struct EnumWindowsState {
    include_minimized: bool,
    windows: Vec<WindowInfo>,
}

unsafe extern "system" fn enum_windows_proc(hwnd: HWND, lparam: LPARAM) -> BOOL {
    // SAFETY: `lparam` points to `EnumWindowsState` alive for the duration of `EnumWindows`.
    let state = unsafe { &mut *(lparam.0 as *mut EnumWindowsState) };
    // SAFETY: `IsWindowVisible` checks visibility of `hwnd`.
    if !unsafe { IsWindowVisible(hwnd) }.as_bool() {
        return BOOL(1);
    }
    if let Ok(info) = query_window_info(hwnd) {
        if !state.include_minimized && info.minimized {
            return BOOL(1);
        }
        if info.bounds.width <= 0 || info.bounds.height <= 0 {
            return BOOL(1);
        }
        state.windows.push(info);
    }
    BOOL(1)
}

fn control_type_name(id: UIA_CONTROLTYPE_ID) -> &'static str {
    if id == UIA_ButtonControlTypeId {
        "Button"
    } else if id == UIA_CheckBoxControlTypeId {
        "CheckBox"
    } else if id == UIA_ComboBoxControlTypeId {
        "ComboBox"
    } else if id == UIA_EditControlTypeId {
        "Edit"
    } else if id == UIA_ListControlTypeId {
        "List"
    } else if id == UIA_ListItemControlTypeId {
        "ListItem"
    } else if id == UIA_MenuControlTypeId {
        "Menu"
    } else if id == UIA_MenuBarControlTypeId {
        "MenuBar"
    } else if id == UIA_MenuItemControlTypeId {
        "MenuItem"
    } else if id == UIA_RadioButtonControlTypeId {
        "RadioButton"
    } else if id == UIA_ScrollBarControlTypeId {
        "ScrollBar"
    } else if id == UIA_StatusBarControlTypeId {
        "StatusBar"
    } else if id == UIA_TabControlTypeId {
        "Tab"
    } else if id == UIA_TabItemControlTypeId {
        "TabItem"
    } else if id == UIA_TextControlTypeId {
        "Text"
    } else if id == UIA_ToolBarControlTypeId {
        "ToolBar"
    } else if id == UIA_TreeControlTypeId {
        "Tree"
    } else if id == UIA_TreeItemControlTypeId {
        "TreeItem"
    } else if id == UIA_WindowControlTypeId {
        "Window"
    } else if id == UIA_PaneControlTypeId {
        "Pane"
    } else if id == UIA_DocumentControlTypeId {
        "Document"
    } else if id == UIA_TableControlTypeId {
        "Table"
    } else if id == UIA_TitleBarControlTypeId {
        "TitleBar"
    } else {
        "Control"
    }
}

#[allow(clippy::too_many_arguments)]
fn build_uia_tree(
    walker: &IUIAutomationTreeWalker,
    el: &IUIAutomationElement,
    path: &[usize],
    depth: usize,
    limits: TreeLimits,
    window_pid: u32,
    policy: &ProcessPolicy,
    node_count: &mut usize,
    truncated: &mut bool,
) -> UiNode {
    *node_count += 1;

    // SAFETY: Standard UI Automation COM getters on a valid `IUIAutomationElement`.
    let control_id = unsafe { el.CurrentControlType() }.unwrap_or(UIA_PaneControlTypeId);
    // SAFETY: Valid COM getter.
    let name = unsafe { el.CurrentName() }
        .map(|b| b.to_string())
        .unwrap_or_default();
    // SAFETY: Valid COM getter.
    let automation_id = unsafe { el.CurrentAutomationId() }
        .ok()
        .map(|b| b.to_string())
        .filter(|s| !s.is_empty());
    // Fail closed: treat `CurrentIsPassword()` error as a password field so ValuePattern is never queried.
    // SAFETY: Valid COM getter.
    let is_password = unsafe { el.CurrentIsPassword() }
        .map(|b| b.as_bool())
        .unwrap_or(true);
    // SAFETY: Valid COM getter.
    let is_enabled = unsafe { el.CurrentIsEnabled() }
        .map(|b| b.as_bool())
        .unwrap_or(true);
    // SAFETY: Valid COM getter.
    let rect = unsafe { el.CurrentBoundingRectangle() }.unwrap_or_default();
    let bounds = Rect {
        x: rect.left,
        y: rect.top,
        width: rect.right.saturating_sub(rect.left),
        height: rect.bottom.saturating_sub(rect.top),
    };

    // Never query ValuePattern on password fields (`is_password == true`).
    let value = if is_password {
        Some("[REDACTED]".to_string())
    } else {
        // SAFETY: Queries optional `IUIAutomationValuePattern`.
        unsafe { el.GetCurrentPatternAs::<IUIAutomationValuePattern>(UIA_ValuePatternId) }
            .ok()
            .and_then(|vp| {
                // SAFETY: `vp` is a valid `IUIAutomationValuePattern` COM interface.
                unsafe { vp.CurrentValue() }.ok()
            })
            .map(|b| b.to_string())
            .filter(|s| !s.is_empty())
    };

    // SAFETY: Queries optional `IUIAutomationInvokePattern`.
    let supports_invoke =
        unsafe { el.GetCurrentPatternAs::<IUIAutomationInvokePattern>(UIA_InvokePatternId) }
            .is_ok();

    let mut children = Vec::new();
    if depth < limits.max_depth {
        // SAFETY: Traverses child elements via `IUIAutomationTreeWalker`.
        let mut child_opt = unsafe { walker.GetFirstChildElement(el) }.ok();
        let mut idx = 0usize;
        while let Some(child) = child_opt {
            if *node_count >= limits.max_nodes {
                *truncated = true;
                break;
            }
            // Enforce process policy on cross-process embedded UIA child subtrees.
            let child_allowed = match unsafe {
                // SAFETY: Valid UIA property getter on `child`.
                child.CurrentProcessId()
            } {
                Ok(raw_pid) if raw_pid > 0 => {
                    let cpid = raw_pid as u32;
                    if cpid == window_pid {
                        true
                    } else {
                        query_process_name(cpid)
                            .is_some_and(|pname| policy.check_process(&pname).is_ok())
                    }
                }
                _ => false,
            };
            if child_allowed {
                let mut next_path = path.to_vec();
                next_path.push(idx);
                children.push(build_uia_tree(
                    walker,
                    &child,
                    &next_path,
                    depth + 1,
                    limits,
                    window_pid,
                    policy,
                    node_count,
                    truncated,
                ));
            }
            idx += 1;
            // SAFETY: Advances to next sibling element.
            child_opt = unsafe { walker.GetNextSiblingElement(&child) }.ok();
        }
    }

    UiNode {
        element_id: format_element_id(path),
        control_type: control_type_name(control_id).to_string(),
        name,
        automation_id,
        value,
        is_password,
        is_enabled,
        supports_invoke,
        bounds,
        children,
    }
}

fn find_element_by_path(
    walker: &IUIAutomationTreeWalker,
    root: &IUIAutomationElement,
    path: &[usize],
) -> Option<IUIAutomationElement> {
    let mut current = root.clone();
    for &target_idx in path {
        // SAFETY: Walks down child index along cached `tree_path`.
        let mut child = unsafe { walker.GetFirstChildElement(&current) }.ok()?;
        for _ in 0..target_idx {
            // SAFETY: Walks sibling elements via `IUIAutomationTreeWalker`.
            child = unsafe { walker.GetNextSiblingElement(&child) }.ok()?;
        }
        current = child;
    }
    Some(current)
}

fn verify_click_target_unoccluded(
    h: HWND,
    screen_x: i32,
    screen_y: i32,
    policy: &ProcessPolicy,
) -> Result<(), BridgeError> {
    let info = query_window_info(h)?;
    policy
        .check_process(&info.process_name)
        .map_err(|d| BridgeError::PermissionDenied(d.to_string()))?;

    // SAFETY: `GetForegroundWindow` safely returns current foreground HWND.
    let fg = unsafe { GetForegroundWindow() };
    if fg != h {
        return Err(BridgeError::PermissionDenied(format!(
            "refusing win_click: target window 0x{:x} does not hold foreground focus",
            h.0 as usize
        )));
    }

    // SAFETY: `WindowFromPoint` and `GetAncestor` query the top-level window owning `(screen_x, screen_y)`.
    let hit = unsafe {
        WindowFromPoint(POINT {
            x: screen_x,
            y: screen_y,
        })
    };
    if hit.is_invalid() {
        return Err(BridgeError::PermissionDenied(format!(
            "refusing win_click: no window at screen point ({screen_x}, {screen_y})"
        )));
    }
    // SAFETY: `hit` is a valid HWND returned by `WindowFromPoint`.
    let root_hit = unsafe { GetAncestor(hit, GA_ROOT) };
    if root_hit != h {
        return Err(BridgeError::PermissionDenied(format!(
            "refusing win_click: point ({screen_x}, {screen_y}) is occluded by another window"
        )));
    }
    Ok(())
}

fn send_mouse_click(
    screen_x: i32,
    screen_y: i32,
    button: MouseButton,
    double_click: bool,
) -> Result<(), BridgeError> {
    // SAFETY: Queries virtual desktop origin X for multi-monitor absolute coordinates.
    let vx = unsafe { GetSystemMetrics(SM_XVIRTUALSCREEN) };
    // SAFETY: Queries virtual desktop origin Y for multi-monitor absolute coordinates.
    let vy = unsafe { GetSystemMetrics(SM_YVIRTUALSCREEN) };
    // SAFETY: Queries virtual desktop width.
    let vw = unsafe { GetSystemMetrics(SM_CXVIRTUALSCREEN) }.max(1);
    // SAFETY: Queries virtual desktop height.
    let vh = unsafe { GetSystemMetrics(SM_CYVIRTUALSCREEN) }.max(1);

    let max_x = i64::from(vx) + i64::from(vw);
    let max_y = i64::from(vy) + i64::from(vh);
    if i64::from(screen_x) < i64::from(vx)
        || i64::from(screen_x) >= max_x
        || i64::from(screen_y) < i64::from(vy)
        || i64::from(screen_y) >= max_y
    {
        return Err(BridgeError::InvalidInput(format!(
            "click point ({screen_x}, {screen_y}) lies outside virtual desktop bounds"
        )));
    }

    let norm_x = (((i64::from(screen_x) - i64::from(vx)) * 65535) / i64::from(vw)) as i32;
    let norm_y = (((i64::from(screen_y) - i64::from(vy)) * 65535) / i64::from(vh)) as i32;

    let (down_flag, up_flag) = match button {
        MouseButton::Left => (MOUSEEVENTF_LEFTDOWN, MOUSEEVENTF_LEFTUP),
        MouseButton::Right => (MOUSEEVENTF_RIGHTDOWN, MOUSEEVENTF_RIGHTUP),
        MouseButton::Middle => (MOUSEEVENTF_MIDDLEDOWN, MOUSEEVENTF_MIDDLEUP),
    };

    let make_mouse = |flags, dx, dy| INPUT {
        r#type: INPUT_MOUSE,
        Anonymous: INPUT_0 {
            mi: MOUSEINPUT {
                dx,
                dy,
                mouseData: 0,
                dwFlags: flags,
                time: 0,
                dwExtraInfo: 0,
            },
        },
    };

    let mut inputs = vec![
        make_mouse(
            MOUSEEVENTF_MOVE | MOUSEEVENTF_ABSOLUTE | MOUSEEVENTF_VIRTUALDESK,
            norm_x,
            norm_y,
        ),
        make_mouse(down_flag, 0, 0),
        make_mouse(up_flag, 0, 0),
    ];
    if double_click {
        inputs.push(make_mouse(down_flag, 0, 0));
        inputs.push(make_mouse(up_flag, 0, 0));
    }

    // SAFETY: `inputs` is a contiguous slice of initialized `INPUT` structs.
    let sent = unsafe { SendInput(&inputs, size_of::<INPUT>() as i32) };
    if sent != inputs.len() as u32 {
        return Err(BridgeError::PlatformError(format!(
            "SendInput mouse click only dispatched {sent}/{} events",
            inputs.len()
        )));
    }
    Ok(())
}

fn send_unicode_string(text: &str) -> Result<usize, BridgeError> {
    let mut inputs = Vec::new();
    let mut units = 0usize;
    for unit in text.encode_utf16() {
        units += 1;
        inputs.push(INPUT {
            r#type: INPUT_KEYBOARD,
            Anonymous: INPUT_0 {
                ki: KEYBDINPUT {
                    wVk: VIRTUAL_KEY(0),
                    wScan: unit,
                    dwFlags: KEYEVENTF_UNICODE,
                    time: 0,
                    dwExtraInfo: 0,
                },
            },
        });
        inputs.push(INPUT {
            r#type: INPUT_KEYBOARD,
            Anonymous: INPUT_0 {
                ki: KEYBDINPUT {
                    wVk: VIRTUAL_KEY(0),
                    wScan: unit,
                    dwFlags: KEYEVENTF_UNICODE | KEYEVENTF_KEYUP,
                    time: 0,
                    dwExtraInfo: 0,
                },
            },
        });
    }
    if inputs.is_empty() {
        return Ok(0);
    }
    // SAFETY: `inputs` is a contiguous slice of initialized `INPUT` structs.
    let sent = unsafe { SendInput(&inputs, size_of::<INPUT>() as i32) };
    if sent != inputs.len() as u32 {
        return Err(BridgeError::PlatformError(format!(
            "SendInput unicode typing only dispatched {sent}/{} events",
            inputs.len()
        )));
    }
    Ok(units)
}

fn parse_virtual_key(token: &str) -> Result<VIRTUAL_KEY, BridgeError> {
    let lower = token.trim().to_ascii_lowercase();
    let vk = match lower.as_str() {
        "ctrl" | "control" => VK_CONTROL,
        "alt" | "menu" => VK_MENU,
        "shift" => VK_SHIFT,
        "enter" | "return" => VK_RETURN,
        "tab" => VK_TAB,
        "esc" | "escape" => VK_ESCAPE,
        "backspace" | "back" => VK_BACK,
        "del" | "delete" => VK_DELETE,
        "space" => VK_SPACE,
        "up" => VK_UP,
        "down" => VK_DOWN,
        "left" => VK_LEFT,
        "right" => VK_RIGHT,
        "home" => VK_HOME,
        "end" => VK_END,
        "pageup" | "pgup" => VK_PRIOR,
        "pagedown" | "pgdn" => VK_NEXT,
        "f1" => VK_F1,
        "f2" => VK_F2,
        "f3" => VK_F3,
        "f4" => VK_F4,
        "f5" => VK_F5,
        "f6" => VK_F6,
        "f7" => VK_F7,
        "f8" => VK_F8,
        "f9" => VK_F9,
        "f10" => VK_F10,
        "f11" => VK_F11,
        "f12" => VK_F12,
        s if s.len() == 1 => {
            let Some(ch) = s.chars().next() else {
                return Err(BridgeError::InvalidInput(format!(
                    "unsupported key {token:?}"
                )));
            };
            if ch.is_ascii_alphanumeric() {
                VIRTUAL_KEY(u16::from(ch.to_ascii_uppercase() as u8))
            } else {
                return Err(BridgeError::InvalidInput(format!(
                    "unsupported key {token:?}"
                )));
            }
        }
        _ => {
            return Err(BridgeError::InvalidInput(format!(
                "unsupported key {token:?}"
            )));
        }
    };
    Ok(vk)
}

fn send_key_chord(combo: &str) -> Result<(), BridgeError> {
    let parts: Vec<&str> = combo
        .split('+')
        .map(str::trim)
        .filter(|p| !p.is_empty())
        .collect();
    if parts.is_empty() {
        return Err(BridgeError::InvalidInput("empty key combo".to_string()));
    }
    let mut vks = Vec::with_capacity(parts.len());
    for part in parts {
        vks.push(parse_virtual_key(part)?);
    }

    let mut inputs = Vec::with_capacity(vks.len() * 2);
    for &vk in &vks {
        inputs.push(INPUT {
            r#type: INPUT_KEYBOARD,
            Anonymous: INPUT_0 {
                ki: KEYBDINPUT {
                    wVk: vk,
                    wScan: 0,
                    dwFlags: Default::default(),
                    time: 0,
                    dwExtraInfo: 0,
                },
            },
        });
    }
    for &vk in vks.iter().rev() {
        inputs.push(INPUT {
            r#type: INPUT_KEYBOARD,
            Anonymous: INPUT_0 {
                ki: KEYBDINPUT {
                    wVk: vk,
                    wScan: 0,
                    dwFlags: KEYEVENTF_KEYUP,
                    time: 0,
                    dwExtraInfo: 0,
                },
            },
        });
    }

    // SAFETY: `inputs` is a contiguous slice of initialized `INPUT` structs.
    let sent = unsafe { SendInput(&inputs, size_of::<INPUT>() as i32) };
    if sent != inputs.len() as u32 {
        if sent > 0 {
            // Release any potentially pressed modifier/chord keys so nothing stays stuck down.
            let release_inputs: Vec<INPUT> = vks
                .iter()
                .rev()
                .map(|&vk| INPUT {
                    r#type: INPUT_KEYBOARD,
                    Anonymous: INPUT_0 {
                        ki: KEYBDINPUT {
                            wVk: vk,
                            wScan: 0,
                            dwFlags: KEYEVENTF_KEYUP,
                            time: 0,
                            dwExtraInfo: 0,
                        },
                    },
                })
                .collect();
            // SAFETY: `release_inputs` is a contiguous slice of initialized `INPUT` structs.
            let _ = unsafe { SendInput(&release_inputs, size_of::<INPUT>() as i32) };
        }
        return Err(BridgeError::PlatformError(format!(
            "SendInput key chord only dispatched {sent}/{} events",
            inputs.len()
        )));
    }
    Ok(())
}

impl DesktopBackend for WindowsBackend {
    fn list_windows(&self, include_minimized: bool) -> Result<Vec<WindowInfo>, BridgeError> {
        let mut state = EnumWindowsState {
            include_minimized,
            windows: Vec::new(),
        };
        // SAFETY: `state` outlives the synchronous `EnumWindows` callback invocation.
        unsafe {
            EnumWindows(
                Some(enum_windows_proc),
                LPARAM(&mut state as *mut EnumWindowsState as isize),
            )
        }
        .map_err(|e| BridgeError::PlatformError(format!("EnumWindows failed: {e}")))?;
        Ok(state.windows)
    }

    fn get_window_info(&self, hwnd: u64) -> Result<WindowInfo, BridgeError> {
        let h = hwnd_from_u64(hwnd)?;
        query_window_info(h)
    }

    fn inspect_tree(
        &self,
        hwnd: u64,
        limits: TreeLimits,
        policy: &ProcessPolicy,
    ) -> Result<InspectTreeData, BridgeError> {
        let h = hwnd_from_u64(hwnd)?;
        let info = query_window_info(h)?;
        policy
            .check_process(&info.process_name)
            .map_err(|d| BridgeError::PermissionDenied(d.to_string()))?;

        let _com = ComGuard::init_multithreaded()?;
        // SAFETY: Standard UI Automation COM instantiation.
        let automation: IUIAutomation =
            unsafe { CoCreateInstance(&CUIAutomation, None, CLSCTX_INPROC_SERVER) }.map_err(
                |e| {
                    BridgeError::PlatformError(format!(
                        "CoCreateInstance(CUIAutomation) failed: {e}"
                    ))
                },
            )?;
        // SAFETY: Resolves UIA root element from validated HWND.
        let root_el = unsafe { automation.ElementFromHandle(h) }
            .map_err(|e| BridgeError::PlatformError(format!("ElementFromHandle failed: {e}")))?;
        // SAFETY: Acquires UIA control-view tree walker.
        let walker = unsafe { automation.ControlViewWalker() }
            .map_err(|e| BridgeError::PlatformError(format!("ControlViewWalker failed: {e}")))?;

        let mut node_count = 0usize;
        let mut truncated = false;
        let root = build_uia_tree(
            &walker,
            &root_el,
            &[],
            0,
            limits,
            info.pid,
            policy,
            &mut node_count,
            &mut truncated,
        );
        Ok(InspectTreeData {
            root,
            node_count,
            truncated,
        })
    }

    fn capture_window_rgba(&self, hwnd: u64) -> Result<CapturedImage, BridgeError> {
        let h = hwnd_from_u64(hwnd)?;
        let rect = query_window_rect(h)?;
        if rect.width <= 0 || rect.height <= 0 {
            return Err(BridgeError::InvalidInput(
                "target window has zero width or height (possibly minimized)".to_string(),
            ));
        }

        let w = rect.width as u32;
        let h_px = rect.height as u32;
        if w > MAX_CAPTURE_DIM || h_px > MAX_CAPTURE_DIM {
            return Err(BridgeError::InvalidInput(format!(
                "window dimensions {w}x{h_px} exceed maximum capture bound {MAX_CAPTURE_DIM}"
            )));
        }
        let byte_len = (w as usize)
            .checked_mul(h_px as usize)
            .and_then(|px| px.checked_mul(4))
            .ok_or_else(|| BridgeError::InvalidInput("window dimensions overflow".to_string()))?;
        if byte_len > MAX_CAPTURE_BYTES {
            return Err(BridgeError::InvalidInput(format!(
                "window capture buffer ({byte_len} bytes) exceeds maximum {MAX_CAPTURE_BYTES} bytes"
            )));
        }

        // SAFETY: Acquires window DC and allocates compatible memory DC + bitmap.
        let src_dc = unsafe { GetWindowDC(Some(h)) };
        if src_dc.is_invalid() {
            return Err(BridgeError::PlatformError("GetWindowDC failed".to_string()));
        }
        let _src_guard = WindowDcGuard {
            hwnd: h,
            hdc: src_dc,
        };

        // SAFETY: Creates compatible memory DC.
        let mem_dc = unsafe { CreateCompatibleDC(Some(src_dc)) };
        if mem_dc.is_invalid() {
            return Err(BridgeError::PlatformError(
                "CreateCompatibleDC failed".to_string(),
            ));
        }
        let _mem_guard = MemDcGuard(mem_dc);

        // SAFETY: Creates compatible GDI bitmap matching window dimensions.
        let bmp = unsafe { CreateCompatibleBitmap(src_dc, rect.width, rect.height) };
        if bmp.is_invalid() {
            return Err(BridgeError::PlatformError(
                "CreateCompatibleBitmap failed".to_string(),
            ));
        }
        let _bmp_guard = GdiObjGuard(bmp.into());

        // SAFETY: Selects bitmap into memory DC before capture; RAII guard restores before `_bmp_guard` drops.
        let prev = unsafe { SelectObject(mem_dc, bmp.into()) };
        if prev.is_invalid() {
            return Err(BridgeError::PlatformError(
                "SelectObject failed for capture bitmap".to_string(),
            ));
        }
        let sel_guard = SelectedObjGuard { hdc: mem_dc, prev };

        // Capture strictly via PrintWindow (no BitBlt screen-surface fallback, which would leak pixels
        // of overlapping blocklisted windows). Try PW_RENDERFULLCONTENT (2) first, then default (0).
        // SAFETY: Captures window contents into offscreen `mem_dc`.
        let printed = unsafe { PrintWindow(h, mem_dc, PRINT_WINDOW_FLAGS(2)) }.as_bool()
            || unsafe {
                // SAFETY: Fallback PrintWindow with default flags into `mem_dc`.
                PrintWindow(h, mem_dc, PRINT_WINDOW_FLAGS(0))
            }
            .as_bool();
        if !printed {
            return Err(BridgeError::PlatformError(format!(
                "PrintWindow failed for 0x{hwnd:x} (refusing unisolated screen BitBlt)"
            )));
        }

        // Restore prior selection before calling GetDIBits.
        drop(sel_guard);

        let mut bmi: BITMAPINFO = unsafe { zeroed() };
        bmi.bmiHeader.biSize = size_of::<BITMAPINFOHEADER>() as u32;
        bmi.bmiHeader.biWidth = rect.width;
        bmi.bmiHeader.biHeight = -rect.height; // top-down DIB
        bmi.bmiHeader.biPlanes = 1;
        bmi.bmiHeader.biBitCount = 32;
        bmi.bmiHeader.biCompression = BI_RGB.0;

        let mut bgra = vec![0u8; byte_len];
        // SAFETY: `bgra` is sized to `w * h * 4` bytes matching top-down 32bpp `BITMAPINFO`.
        let lines = unsafe {
            GetDIBits(
                mem_dc,
                bmp,
                0,
                h_px,
                Some(bgra.as_mut_ptr() as *mut c_void),
                &mut bmi,
                DIB_RGB_COLORS,
            )
        };
        if lines == 0 {
            return Err(BridgeError::PlatformError("GetDIBits failed".to_string()));
        }

        // Convert BGRA -> RGBA in place.
        let (pixels, _) = bgra.as_chunks_mut::<4>();
        for px in pixels {
            px.swap(0, 2);
            px[3] = 255;
        }

        Ok(CapturedImage {
            width: w,
            height: h_px,
            rgba: bgra,
        })
    }

    fn focus_window(&self, hwnd: u64) -> Result<(), BridgeError> {
        let h = hwnd_from_u64(hwnd)?;
        // SAFETY: Checks whether the window is minimized before restoring.
        if unsafe { IsIconic(h) }.as_bool() {
            // SAFETY: Restores minimized window prior to bringing it to foreground.
            let _ = unsafe { ShowWindow(h, SW_RESTORE) };
        }
        // SAFETY: Sets foreground window for validated HWND.
        if !unsafe { SetForegroundWindow(h) }.as_bool() {
            return Err(BridgeError::PlatformError(format!(
                "SetForegroundWindow denied for 0x{hwnd:x}"
            )));
        }
        Ok(())
    }

    fn click_element(
        &self,
        hwnd: u64,
        element: &CachedElement,
        button: MouseButton,
        double_click: bool,
        policy: &ProcessPolicy,
    ) -> Result<ClickOutcome, BridgeError> {
        let h = hwnd_from_u64(hwnd)?;
        let info = query_window_info(h)?;
        policy
            .check_process(&info.process_name)
            .map_err(|d| BridgeError::PermissionDenied(d.to_string()))?;
        if info.pid != element.pid {
            return Err(BridgeError::PermissionDenied(
                "window PID changed since win_inspect_tree; re-inspect window".to_string(),
            ));
        }

        let _com = ComGuard::init_multithreaded()?;
        // SAFETY: Standard UI Automation COM instantiation.
        let automation: IUIAutomation =
            unsafe { CoCreateInstance(&CUIAutomation, None, CLSCTX_INPROC_SERVER) }.map_err(
                |e| {
                    BridgeError::PlatformError(format!(
                        "CoCreateInstance(CUIAutomation) failed: {e}"
                    ))
                },
            )?;
        // SAFETY: Resolves UIA root element from validated HWND.
        let root_el = unsafe { automation.ElementFromHandle(h) }
            .map_err(|e| BridgeError::PlatformError(format!("ElementFromHandle failed: {e}")))?;
        // SAFETY: Acquires UIA control-view tree walker.
        let walker = unsafe { automation.ControlViewWalker() }
            .map_err(|e| BridgeError::PlatformError(format!("ControlViewWalker failed: {e}")))?;
        let target_el =
            find_element_by_path(&walker, &root_el, &element.tree_path).ok_or_else(|| {
                BridgeError::NotFound(format!(
                    "elementId {:?} no longer resolves in live UIA tree; re-inspect window",
                    element.element_id
                ))
            })?;

        // Verify live UIA element belongs to the inspected window process.
        // SAFETY: Valid UIA property getter on `target_el`.
        let live_pid = unsafe { target_el.CurrentProcessId() }.unwrap_or(0);
        if live_pid <= 0 || live_pid as u32 != element.pid {
            return Err(BridgeError::PermissionDenied(format!(
                "live UIA element PID ({live_pid}) does not match inspected window PID ({})",
                element.pid
            )));
        }

        // SAFETY: Reads live bounding rectangle of the target UIA element.
        let live_rect = unsafe { target_el.CurrentBoundingRectangle() }.unwrap_or_default();
        let live_bounds = Rect {
            x: live_rect.left,
            y: live_rect.top,
            width: live_rect.right.saturating_sub(live_rect.left),
            height: live_rect.bottom.saturating_sub(live_rect.top),
        };
        let target_bounds = if live_bounds.is_valid() {
            live_bounds
        } else {
            element.bounds
        };
        let (cx, cy) = target_bounds.center();

        if button == MouseButton::Left && !double_click && element.supports_invoke {
            // SAFETY: Queries optional `IUIAutomationInvokePattern`.
            if let Ok(invoke_pat) = unsafe {
                target_el.GetCurrentPatternAs::<IUIAutomationInvokePattern>(UIA_InvokePatternId)
            } && unsafe {
                // SAFETY: Invokes live verified UIA element cleanly without mouse warping.
                invoke_pat.Invoke()
            }
            .is_ok()
            {
                return Ok(ClickOutcome {
                    method: "uia_invoke".to_string(),
                    screen_x: cx,
                    screen_y: cy,
                });
            }
        }

        if cx < info.bounds.x
            || cy < info.bounds.y
            || cx >= info.bounds.x.saturating_add(info.bounds.width)
            || cy >= info.bounds.y.saturating_add(info.bounds.height)
        {
            return Err(BridgeError::InvalidInput(format!(
                "live element center ({cx}, {cy}) lies outside current window bounds"
            )));
        }

        self.focus_window(hwnd)?;
        verify_click_target_unoccluded(h, cx, cy, policy)?;
        send_mouse_click(cx, cy, button, double_click)?;
        Ok(ClickOutcome {
            method: "send_input_element_center".to_string(),
            screen_x: cx,
            screen_y: cy,
        })
    }

    fn click_point(
        &self,
        hwnd: u64,
        screen_x: i32,
        screen_y: i32,
        button: MouseButton,
        double_click: bool,
        policy: &ProcessPolicy,
    ) -> Result<ClickOutcome, BridgeError> {
        let h = hwnd_from_u64(hwnd)?;
        self.focus_window(hwnd)?;
        verify_click_target_unoccluded(h, screen_x, screen_y, policy)?;
        send_mouse_click(screen_x, screen_y, button, double_click)?;
        Ok(ClickOutcome {
            method: "send_input_coords".to_string(),
            screen_x,
            screen_y,
        })
    }

    fn type_text(
        &self,
        hwnd: u64,
        text: Option<&str>,
        keys: &[String],
    ) -> Result<TypeOutcome, BridgeError> {
        let h = hwnd_from_u64(hwnd)?;
        self.focus_window(hwnd)?;

        let verify_foreground = || -> Result<(), BridgeError> {
            // TOCTOU defense: verify target HWND actually owns foreground focus before injecting keystrokes.
            // SAFETY: `GetForegroundWindow` safely returns current foreground HWND.
            let fg = unsafe { GetForegroundWindow() };
            if fg != h {
                return Err(BridgeError::PermissionDenied(format!(
                    "refusing win_type: target window 0x{hwnd:x} does not hold foreground focus"
                )));
            }
            Ok(())
        };

        let mut chars_typed = 0usize;
        if let Some(txt) = text {
            verify_foreground()?;
            chars_typed = send_unicode_string(txt)?;
        }
        for combo in keys {
            verify_foreground()?;
            send_key_chord(combo)?;
        }
        Ok(TypeOutcome {
            chars_typed,
            keys_sent: keys.len(),
        })
    }
}
