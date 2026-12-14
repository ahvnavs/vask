//! Stdio MCP JSON-RPC 2.0 server (`initialize`, `notifications/initialized`, `tools/list`, `tools/call`).

use crate::backend::{BridgeError, DesktopBackend, MouseButton, WindowInfo};
use crate::png::{
    DEFAULT_MAX_DIMENSION, DEFAULT_MAX_PNG_BYTES, base64_encode, encode_rgba_png_bounded,
};
use crate::policy::{ProcessPolicy, normalize_process_name, validate_key_combo};
use crate::protocol::{
    CallToolResult, JsonRpcRequest, JsonRpcResponse, MAX_TEXT_INPUT_CHARS, ToolContent,
    bridge_tools, format_hwnd, negotiate_protocol_version, parse_hwnd_value,
};
use crate::tree::{
    ElementCache, MAX_FIELD_BYTES, TreeLimits, collect_cached_elements, sanitize_node,
    truncate_utf8,
};
use serde_json::{Value, json};
use std::io::{self, BufRead, Write};

const MAX_FRAME_BYTES: usize = 4 * 1024 * 1024;

pub struct McpBridgeServer<B: DesktopBackend> {
    backend: B,
    policy: ProcessPolicy,
    cache: ElementCache,
    initialized: bool,
}

impl<B: DesktopBackend> McpBridgeServer<B> {
    pub fn new(backend: B, policy: ProcessPolicy) -> Self {
        Self {
            backend,
            policy,
            cache: ElementCache::default(),
            initialized: false,
        }
    }

    /// Runs the line-delimited JSON-RPC 2.0 stdio loop until EOF.
    pub fn serve<R: BufRead, W: Write>(&mut self, mut reader: R, mut writer: W) -> io::Result<()> {
        let mut buf = Vec::with_capacity(4096);
        loop {
            buf.clear();
            let (read, oversized) = read_bounded_line(&mut reader, &mut buf, MAX_FRAME_BYTES)?;
            if read == 0 {
                break;
            }
            if oversized {
                let resp =
                    JsonRpcResponse::err(Value::Null, -32600, "request frame exceeds 4 MiB limit");
                write_response(&mut writer, &resp)?;
                continue;
            }
            let Ok(line) = std::str::from_utf8(&buf) else {
                let resp = JsonRpcResponse::err(
                    Value::Null,
                    -32700,
                    "parse error: request is not valid UTF-8",
                );
                write_response(&mut writer, &resp)?;
                continue;
            };
            let trimmed = line.trim();
            if trimmed.is_empty() {
                continue;
            }

            if let Some(resp) = self.handle_raw_line(trimmed) {
                write_response(&mut writer, &resp)?;
            }
        }
        Ok(())
    }

    pub fn handle_raw_line(&mut self, line: &str) -> Option<JsonRpcResponse> {
        let raw_val: Value = match serde_json::from_str(line) {
            Ok(v) => v,
            Err(err) => {
                return Some(JsonRpcResponse::err(
                    Value::Null,
                    -32700,
                    format!("parse error: {err}"),
                ));
            }
        };
        let raw_obj = raw_val.as_object();
        let has_id_field = raw_obj.is_some_and(|obj| obj.contains_key("id"));
        let extracted_id = raw_obj
            .and_then(|obj| obj.get("id"))
            .filter(|v| is_valid_rpc_id(v))
            .cloned()
            .unwrap_or(Value::Null);

        let req: JsonRpcRequest = match serde_json::from_value(raw_val) {
            Ok(r) => r,
            Err(err) => {
                return Some(JsonRpcResponse::err(
                    extracted_id,
                    -32600,
                    format!("invalid request: {err}"),
                ));
            }
        };

        if !has_id_field {
            if req.jsonrpc == "2.0"
                && (req.method == "notifications/initialized" || req.method == "initialized")
            {
                self.initialized = true;
            }
            return None;
        }

        let Some(id) = req.id else {
            return Some(JsonRpcResponse::err(
                Value::Null,
                -32600,
                "request id must not be null",
            ));
        };

        if !is_valid_rpc_id(&id) {
            return Some(JsonRpcResponse::err(
                Value::Null,
                -32600,
                "request id must be a string or integer",
            ));
        }

        if req.jsonrpc != "2.0" {
            return Some(JsonRpcResponse::err(id, -32600, "jsonrpc must be '2.0'"));
        }

        Some(self.dispatch_request(id, &req.method, req.params))
    }

    fn dispatch_request(
        &mut self,
        id: Value,
        method: &str,
        params: Option<Value>,
    ) -> JsonRpcResponse {
        match method {
            "initialize" => {
                let requested_ver = params
                    .as_ref()
                    .and_then(|v| v.get("protocolVersion"))
                    .and_then(Value::as_str);
                let negotiated = negotiate_protocol_version(requested_ver);
                self.initialized = true;
                JsonRpcResponse::ok(
                    id,
                    json!({
                        "protocolVersion": negotiated,
                        "capabilities": {
                            "tools": {
                                "listChanged": false
                            }
                        },
                        "serverInfo": {
                            "name": "vask-win-bridge",
                            "version": env!("CARGO_PKG_VERSION")
                        }
                    }),
                )
            }
            "ping" => JsonRpcResponse::ok(id, json!({})),
            "tools/list" => {
                if !self.initialized {
                    return JsonRpcResponse::err(
                        id,
                        -32002,
                        "server not initialized; call initialize first",
                    );
                }
                let tools = bridge_tools();
                JsonRpcResponse::ok(id, json!({ "tools": tools }))
            }
            "tools/call" => {
                if !self.initialized {
                    return JsonRpcResponse::err(
                        id,
                        -32002,
                        "server not initialized; call initialize first",
                    );
                }
                self.handle_tools_call(id, params)
            }
            _ => JsonRpcResponse::err(id, -32601, format!("method not found: {method}")),
        }
    }

    fn handle_tools_call(&mut self, id: Value, params: Option<Value>) -> JsonRpcResponse {
        let Some(obj) = params.as_ref().and_then(Value::as_object) else {
            return JsonRpcResponse::err(
                id,
                -32602,
                "tools/call requires an object params payload",
            );
        };
        let Some(tool_name) = obj.get("name").and_then(Value::as_str) else {
            return JsonRpcResponse::err(id, -32602, "tools/call requires string 'name'");
        };
        let args = obj.get("arguments").cloned().unwrap_or_else(|| json!({}));
        let Some(args_obj) = args.as_object() else {
            return JsonRpcResponse::err(id, -32602, "tools/call 'arguments' must be an object");
        };

        let result = match tool_name {
            "win_list_windows" => self.tool_list_windows(args_obj),
            "win_inspect_tree" => self.tool_inspect_tree(args_obj),
            "win_screenshot" => self.tool_screenshot(args_obj),
            "win_focus_window" => self.tool_focus_window(args_obj),
            "win_click" => self.tool_click(args_obj),
            "win_type" => self.tool_type(args_obj),
            other => {
                return JsonRpcResponse::err(id, -32602, format!("unknown tool {other:?}"));
            }
        };

        match serde_json::to_value(&result) {
            Ok(val) => JsonRpcResponse::ok(id, val),
            Err(err) => JsonRpcResponse::err(id, -32603, format!("serialize tool result: {err}")),
        }
    }

    fn require_allowed_window(&self, hwnd: u64) -> Result<WindowInfo, CallToolResult> {
        let info = self
            .backend
            .get_window_info(hwnd)
            .map_err(|e| CallToolResult::error(e.to_string()))?;
        if let Err(denial) = self.policy.check_process(&info.process_name) {
            return Err(CallToolResult::error(denial.to_string()));
        }
        Ok(info)
    }

    fn tool_list_windows(&self, args: &serde_json::Map<String, Value>) -> CallToolResult {
        let include_minimized = match optional_bool(args, "includeMinimized") {
            Ok(v) => v.unwrap_or(false),
            Err(res) => return res,
        };

        let raw_windows = match self.backend.list_windows(include_minimized) {
            Ok(w) => w,
            Err(e) => return CallToolResult::error(e.to_string()),
        };

        let mut allowed = Vec::new();
        let mut filtered_count = 0usize;
        for w in raw_windows {
            if self.policy.check_process(&w.process_name).is_ok() {
                allowed.push(json!({
                    "hwnd": format_hwnd(w.hwnd),
                    "title": truncate_utf8(&w.title, MAX_FIELD_BYTES),
                    "processName": normalize_process_name(&w.process_name),
                    "pid": w.pid,
                    "minimized": w.minimized,
                    "bounds": w.bounds,
                }));
            } else {
                filtered_count += 1;
            }
        }

        let summary = format!(
            "Found {} allowed top-level window(s) ({} restricted window(s) hidden).",
            allowed.len(),
            filtered_count
        );
        CallToolResult::text_ok(
            summary,
            json!({
                "windows": allowed,
                "filteredCount": filtered_count,
            }),
        )
    }

    fn tool_inspect_tree(&mut self, args: &serde_json::Map<String, Value>) -> CallToolResult {
        let hwnd = match require_hwnd(args) {
            Ok(h) => h,
            Err(res) => return res,
        };

        let info = match self.require_allowed_window(hwnd) {
            Ok(i) => i,
            Err(res) => return res,
        };

        let max_depth = match optional_usize(args, "maxDepth") {
            Ok(v) => v,
            Err(res) => return res,
        };
        let max_nodes = match optional_usize(args, "maxNodes") {
            Ok(v) => v,
            Err(res) => return res,
        };
        let limits = TreeLimits::clamped(max_depth, max_nodes);

        let mut data = match self.backend.inspect_tree(hwnd, limits, &self.policy) {
            Ok(d) => d,
            Err(e) => return CallToolResult::error(e.to_string()),
        };

        sanitize_node(&mut data.root);
        let norm_proc = normalize_process_name(&info.process_name);
        let safe_title = truncate_utf8(&info.title, MAX_FIELD_BYTES);
        let elements = collect_cached_elements(hwnd, info.pid, &norm_proc, &data.root);
        self.cache.store_window_elements(hwnd, elements);

        let structured = json!({
            "hwnd": format_hwnd(hwnd),
            "title": safe_title,
            "processName": norm_proc,
            "pid": info.pid,
            "nodeCount": data.node_count,
            "truncated": data.truncated,
            "tree": data.root,
        });
        let text = serde_json::to_string_pretty(&structured).unwrap_or_else(|_| {
            format!(
                "Inspected {} nodes in {}",
                data.node_count,
                format_hwnd(hwnd)
            )
        });
        CallToolResult::text_ok(text, structured)
    }

    fn tool_screenshot(&self, args: &serde_json::Map<String, Value>) -> CallToolResult {
        let hwnd = match require_hwnd(args) {
            Ok(h) => h,
            Err(res) => return res,
        };
        let info = match self.require_allowed_window(hwnd) {
            Ok(i) => i,
            Err(res) => return res,
        };

        let max_width = match optional_u32(args, "maxWidth") {
            Ok(v) => v
                .map(|n| n.min(DEFAULT_MAX_DIMENSION))
                .unwrap_or(DEFAULT_MAX_DIMENSION),
            Err(res) => return res,
        };
        let max_height = match optional_u32(args, "maxHeight") {
            Ok(v) => v
                .map(|n| n.min(DEFAULT_MAX_DIMENSION))
                .unwrap_or(DEFAULT_MAX_DIMENSION),
            Err(res) => return res,
        };
        let max_bytes = match optional_usize(args, "maxBytes") {
            Ok(v) => v.unwrap_or(DEFAULT_MAX_PNG_BYTES),
            Err(res) => return res,
        };

        let captured = match self.backend.capture_window_rgba(hwnd) {
            Ok(img) => img,
            Err(e) => return CallToolResult::error(e.to_string()),
        };

        let encoded = match encode_rgba_png_bounded(
            captured.width,
            captured.height,
            &captured.rgba,
            max_width,
            max_height,
            max_bytes,
        ) {
            Ok(png) => png,
            Err(e) => return CallToolResult::error(e),
        };

        let b64 = base64_encode(&encoded.bytes);
        let norm_proc = normalize_process_name(&info.process_name);
        let safe_title = truncate_utf8(&info.title, MAX_FIELD_BYTES);
        let summary = format!(
            "Captured {} ({}) {}x{} PNG ({} bytes, original {}x{}).",
            format_hwnd(hwnd),
            norm_proc,
            encoded.width,
            encoded.height,
            encoded.bytes.len(),
            encoded.original_width,
            encoded.original_height
        );

        CallToolResult {
            content: vec![
                ToolContent::Image {
                    data: b64,
                    mime_type: "image/png".to_string(),
                },
                ToolContent::Text { text: summary },
            ],
            structured_content: Some(json!({
                "hwnd": format_hwnd(hwnd),
                "title": safe_title,
                "processName": norm_proc,
                "mimeType": "image/png",
                "width": encoded.width,
                "height": encoded.height,
                "originalWidth": encoded.original_width,
                "originalHeight": encoded.original_height,
                "byteSize": encoded.bytes.len(),
            })),
            is_error: false,
        }
    }

    fn tool_focus_window(&self, args: &serde_json::Map<String, Value>) -> CallToolResult {
        let hwnd = match require_hwnd(args) {
            Ok(h) => h,
            Err(res) => return res,
        };
        let info = match self.require_allowed_window(hwnd) {
            Ok(i) => i,
            Err(res) => return res,
        };
        if let Err(e) = self.backend.focus_window(hwnd) {
            return CallToolResult::error(e.to_string());
        }
        let norm_proc = normalize_process_name(&info.process_name);
        let safe_title = truncate_utf8(&info.title, MAX_FIELD_BYTES);
        CallToolResult::text_ok(
            format!("Focused window {} ({}).", format_hwnd(hwnd), norm_proc),
            json!({
                "hwnd": format_hwnd(hwnd),
                "title": safe_title,
                "processName": norm_proc,
                "focused": true,
            }),
        )
    }

    fn tool_click(&self, args: &serde_json::Map<String, Value>) -> CallToolResult {
        let hwnd = match require_hwnd(args) {
            Ok(h) => h,
            Err(res) => return res,
        };
        let info = match self.require_allowed_window(hwnd) {
            Ok(i) => i,
            Err(res) => return res,
        };

        let button = match args.get("button") {
            None | Some(Value::Null) => MouseButton::Left,
            Some(Value::String(s)) => match MouseButton::parse(Some(s)) {
                Ok(b) => b,
                Err(e) => return CallToolResult::error(e),
            },
            Some(_) => return CallToolResult::error("'button' must be a string"),
        };
        let double_click = match optional_bool(args, "doubleClick") {
            Ok(v) => v.unwrap_or(false),
            Err(res) => return res,
        };

        let element_id = args
            .get("elementId")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty());

        let outcome = if let Some(el_id) = element_id {
            let Some(cached) = self.cache.get(hwnd, el_id) else {
                return CallToolResult::error(format!(
                    "elementId {el_id:?} not found in cached tree for {}; run win_inspect_tree first",
                    format_hwnd(hwnd)
                ));
            };
            if cached.pid != info.pid
                || normalize_process_name(&cached.process_name)
                    != normalize_process_name(&info.process_name)
            {
                return CallToolResult::error(
                    "cached element belongs to a different process than current hwnd; re-inspect window",
                );
            }
            if !cached.bounds.is_valid() {
                return CallToolResult::error(format!(
                    "elementId {el_id:?} has zero-area bounding rect"
                ));
            }
            let (cx, cy) = cached.bounds.center();
            if cx < info.bounds.x
                || cy < info.bounds.y
                || cx >= info.bounds.x.saturating_add(info.bounds.width)
                || cy >= info.bounds.y.saturating_add(info.bounds.height)
            {
                return CallToolResult::error(format!(
                    "elementId {el_id:?} center ({cx}, {cy}) lies outside current window bounds; re-inspect window"
                ));
            }
            match self
                .backend
                .click_element(hwnd, cached, button, double_click, &self.policy)
            {
                Ok(o) => o,
                Err(e) => return CallToolResult::error(e.to_string()),
            }
        } else {
            let x = args.get("x").and_then(Value::as_i64);
            let y = args.get("y").and_then(Value::as_i64);
            let (Some(rx), Some(ry)) = (x, y) else {
                return CallToolResult::error(
                    "win_click requires either 'elementId' or both integer window-relative 'x' and 'y'",
                );
            };
            if rx < 0
                || ry < 0
                || rx >= i64::from(info.bounds.width)
                || ry >= i64::from(info.bounds.height)
            {
                return CallToolResult::error(format!(
                    "window-relative click ({rx}, {ry}) is outside window bounds {}x{}",
                    info.bounds.width, info.bounds.height
                ));
            }
            let screen_x = info.bounds.x.saturating_add(rx as i32);
            let screen_y = info.bounds.y.saturating_add(ry as i32);
            match self.backend.click_point(
                hwnd,
                screen_x,
                screen_y,
                button,
                double_click,
                &self.policy,
            ) {
                Ok(o) => o,
                Err(e) => return CallToolResult::error(e.to_string()),
            }
        };

        let norm_proc = normalize_process_name(&info.process_name);
        CallToolResult::text_ok(
            format!(
                "Clicked {} ({}) via {} at ({}, {}) [{}].",
                format_hwnd(hwnd),
                norm_proc,
                outcome.method,
                outcome.screen_x,
                outcome.screen_y,
                button.as_str()
            ),
            json!({
                "hwnd": format_hwnd(hwnd),
                "processName": norm_proc,
                "method": outcome.method,
                "screenX": outcome.screen_x,
                "screenY": outcome.screen_y,
                "button": button.as_str(),
                "doubleClick": double_click,
            }),
        )
    }

    fn tool_type(&self, args: &serde_json::Map<String, Value>) -> CallToolResult {
        let hwnd = match require_hwnd(args) {
            Ok(h) => h,
            Err(res) => return res,
        };
        let info = match self.require_allowed_window(hwnd) {
            Ok(i) => i,
            Err(res) => return res,
        };

        let text = match args.get("text") {
            None | Some(Value::Null) => None,
            Some(Value::String(s)) => Some(s.as_str()),
            Some(_) => return CallToolResult::error("'text' must be a string"),
        };
        if let Some(t) = text
            && t.chars().count() > MAX_TEXT_INPUT_CHARS
        {
            return CallToolResult::error(format!(
                "text exceeds maximum length of {MAX_TEXT_INPUT_CHARS} characters"
            ));
        }

        let mut keys = Vec::new();
        if let Some(arr) = args.get("keys") {
            let Some(items) = arr.as_array() else {
                return CallToolResult::error("'keys' must be an array of key strings");
            };
            for item in items {
                let Some(s) = item.as_str() else {
                    return CallToolResult::error("all entries in 'keys' must be strings");
                };
                keys.push(s.to_string());
            }
        }
        if let Err(err) = validate_key_combo(&keys) {
            return CallToolResult::error(err);
        }

        if text.is_none_or(str::is_empty) && keys.is_empty() {
            return CallToolResult::error("win_type requires non-empty 'text' or 'keys'");
        }

        let outcome = match self.backend.type_text(hwnd, text, &keys) {
            Ok(o) => o,
            Err(e) => return CallToolResult::error(e.to_string()),
        };

        let norm_proc = normalize_process_name(&info.process_name);
        CallToolResult::text_ok(
            format!(
                "Typed {} char(s) and {} key(s) into {} ({}).",
                outcome.chars_typed,
                outcome.keys_sent,
                format_hwnd(hwnd),
                norm_proc
            ),
            json!({
                "hwnd": format_hwnd(hwnd),
                "processName": norm_proc,
                "charsTyped": outcome.chars_typed,
                "keysSent": outcome.keys_sent,
            }),
        )
    }
}

fn is_valid_rpc_id(val: &Value) -> bool {
    match val {
        Value::String(_) => true,
        Value::Number(n) => n.is_i64() || n.is_u64(),
        _ => false,
    }
}

fn optional_bool(
    args: &serde_json::Map<String, Value>,
    key: &str,
) -> Result<Option<bool>, CallToolResult> {
    match args.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(Value::Bool(b)) => Ok(Some(*b)),
        Some(_) => Err(CallToolResult::error(format!("'{key}' must be a boolean"))),
    }
}

fn optional_usize(
    args: &serde_json::Map<String, Value>,
    key: &str,
) -> Result<Option<usize>, CallToolResult> {
    match args.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(Value::Number(n)) => {
            let Some(u) = n.as_u64() else {
                return Err(CallToolResult::error(format!(
                    "'{key}' must be a non-negative integer"
                )));
            };
            usize::try_from(u).map(Some).map_err(|_| {
                CallToolResult::error(format!("'{key}' exceeds platform integer size"))
            })
        }
        Some(_) => Err(CallToolResult::error(format!(
            "'{key}' must be a non-negative integer"
        ))),
    }
}

fn optional_u32(
    args: &serde_json::Map<String, Value>,
    key: &str,
) -> Result<Option<u32>, CallToolResult> {
    match args.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(Value::Number(n)) => {
            let Some(u) = n.as_u64() else {
                return Err(CallToolResult::error(format!(
                    "'{key}' must be a non-negative integer"
                )));
            };
            Ok(Some(u32::try_from(u).unwrap_or(u32::MAX)))
        }
        Some(_) => Err(CallToolResult::error(format!(
            "'{key}' must be a non-negative integer"
        ))),
    }
}

fn require_hwnd(args: &serde_json::Map<String, Value>) -> Result<u64, CallToolResult> {
    let Some(raw) = args.get("hwnd") else {
        return Err(CallToolResult::error("missing required parameter 'hwnd'"));
    };
    parse_hwnd_value(raw).map_err(CallToolResult::error)
}

fn read_bounded_line<R: BufRead>(
    reader: &mut R,
    out: &mut Vec<u8>,
    max_bytes: usize,
) -> io::Result<(usize, bool)> {
    let mut total = 0usize;
    let mut oversized = false;
    loop {
        let avail = reader.fill_buf()?;
        if avail.is_empty() {
            return Ok((total, oversized));
        }
        if let Some(pos) = avail.iter().position(|&b| b == b'\n') {
            let take = pos + 1;
            let next_total = total.saturating_add(take);
            if next_total <= max_bytes.saturating_add(1) && !oversized {
                out.extend_from_slice(&avail[..take]);
            } else {
                oversized = true;
            }
            reader.consume(take);
            return Ok((next_total, oversized));
        }
        let len = avail.len();
        let next_total = total.saturating_add(len);
        if next_total <= max_bytes.saturating_add(1) && !oversized {
            out.extend_from_slice(avail);
        } else {
            oversized = true;
        }
        reader.consume(len);
        total = next_total;
    }
}

fn write_response<W: Write>(writer: &mut W, resp: &JsonRpcResponse) -> io::Result<()> {
    serde_json::to_writer(&mut *writer, resp)
        .map_err(|e| io::Error::other(format!("serialize response: {e}")))?;
    writer.write_all(b"\n")?;
    writer.flush()
}

// Keep unused error variant warning-free on non-Windows targets where NotFound is constructed in tests.
#[allow(dead_code)]
fn _keep_bridge_error_variants(_: BridgeError) {}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::backend::{CapturedImage, ClickOutcome, InspectTreeData, TypeOutcome};
    use crate::tree::{CachedElement, Rect, UiNode};
    use std::cell::RefCell;
    use std::io::Cursor;

    struct MockBackend {
        windows: Vec<WindowInfo>,
        clicks: RefCell<Vec<String>>,
        typed: RefCell<Vec<String>>,
    }

    impl MockBackend {
        fn sample() -> Self {
            Self {
                windows: vec![
                    WindowInfo {
                        hwnd: 0x1001,
                        title: "Untitled - Notepad".to_string(),
                        process_name: "C:\\Windows\\System32\\notepad.exe".to_string(),
                        pid: 4201,
                        minimized: false,
                        bounds: Rect {
                            x: 100,
                            y: 100,
                            width: 800,
                            height: 600,
                        },
                    },
                    WindowInfo {
                        hwnd: 0x2002,
                        title: "Windows PowerShell".to_string(),
                        process_name:
                            "C:\\Windows\\System32\\WindowsPowerShell\\v1.0\\powershell.exe"
                                .to_string(),
                        pid: 4202,
                        minimized: false,
                        bounds: Rect {
                            x: 0,
                            y: 0,
                            width: 800,
                            height: 500,
                        },
                    },
                    WindowInfo {
                        hwnd: 0x3003,
                        title: "Windows Security".to_string(),
                        process_name: "CredentialUIBroker.exe".to_string(),
                        pid: 4203,
                        minimized: false,
                        bounds: Rect {
                            x: 200,
                            y: 200,
                            width: 400,
                            height: 300,
                        },
                    },
                    WindowInfo {
                        hwnd: 0x4004,
                        title: "1Password Vault".to_string(),
                        process_name: "1Password.exe".to_string(),
                        pid: 4204,
                        minimized: false,
                        bounds: Rect {
                            x: 50,
                            y: 50,
                            width: 600,
                            height: 500,
                        },
                    },
                    WindowInfo {
                        hwnd: 0x5005,
                        title: "Calculator".to_string(),
                        process_name: "calc.exe".to_string(),
                        pid: 4205,
                        minimized: false,
                        bounds: Rect {
                            x: 300,
                            y: 300,
                            width: 320,
                            height: 480,
                        },
                    },
                ],
                clicks: RefCell::new(Vec::new()),
                typed: RefCell::new(Vec::new()),
            }
        }
    }

    impl DesktopBackend for MockBackend {
        fn list_windows(&self, include_minimized: bool) -> Result<Vec<WindowInfo>, BridgeError> {
            Ok(self
                .windows
                .iter()
                .filter(|w| include_minimized || !w.minimized)
                .cloned()
                .collect())
        }

        fn get_window_info(&self, hwnd: u64) -> Result<WindowInfo, BridgeError> {
            self.windows
                .iter()
                .find(|w| w.hwnd == hwnd)
                .cloned()
                .ok_or_else(|| BridgeError::NotFound(format!("window 0x{hwnd:x} not found")))
        }

        fn inspect_tree(
            &self,
            hwnd: u64,
            _limits: TreeLimits,
            _policy: &ProcessPolicy,
        ) -> Result<InspectTreeData, BridgeError> {
            let info = self.get_window_info(hwnd)?;
            let root = UiNode {
                element_id: "el_root".to_string(),
                control_type: "Window".to_string(),
                name: info.title,
                automation_id: None,
                value: None,
                is_password: false,
                is_enabled: true,
                supports_invoke: false,
                bounds: info.bounds,
                children: vec![
                    UiNode {
                        element_id: "el_0".to_string(),
                        control_type: "Button".to_string(),
                        name: "Save".to_string(),
                        automation_id: Some("btnSave".to_string()),
                        value: None,
                        is_password: false,
                        is_enabled: true,
                        supports_invoke: true,
                        bounds: Rect {
                            x: 120,
                            y: 130,
                            width: 80,
                            height: 30,
                        },
                        children: Vec::new(),
                    },
                    UiNode {
                        element_id: "el_1".to_string(),
                        control_type: "Edit".to_string(),
                        name: "Master Secret".to_string(),
                        automation_id: Some("txtPwd".to_string()),
                        value: Some("raw-password-should-not-leak".to_string()),
                        is_password: true,
                        is_enabled: true,
                        supports_invoke: false,
                        bounds: Rect {
                            x: 120,
                            y: 180,
                            width: 200,
                            height: 28,
                        },
                        children: Vec::new(),
                    },
                ],
            };
            Ok(InspectTreeData {
                root,
                node_count: 3,
                truncated: false,
            })
        }

        fn capture_window_rgba(&self, _hwnd: u64) -> Result<CapturedImage, BridgeError> {
            let w = 640u32;
            let h = 480u32;
            let mut rgba = vec![245u8; (w as usize) * (h as usize) * 4];
            let (pixels, _) = rgba.as_chunks_mut::<4>();
            for px in pixels {
                px[3] = 255;
            }
            Ok(CapturedImage {
                width: w,
                height: h,
                rgba,
            })
        }

        fn focus_window(&self, _hwnd: u64) -> Result<(), BridgeError> {
            Ok(())
        }

        fn click_element(
            &self,
            hwnd: u64,
            element: &CachedElement,
            _button: MouseButton,
            _double_click: bool,
            _policy: &ProcessPolicy,
        ) -> Result<ClickOutcome, BridgeError> {
            self.clicks
                .borrow_mut()
                .push(format!("0x{hwnd:x}:{}", element.element_id));
            let (cx, cy) = element.bounds.center();
            Ok(ClickOutcome {
                method: "uia_invoke".to_string(),
                screen_x: cx,
                screen_y: cy,
            })
        }

        fn click_point(
            &self,
            hwnd: u64,
            screen_x: i32,
            screen_y: i32,
            _button: MouseButton,
            _double_click: bool,
            _policy: &ProcessPolicy,
        ) -> Result<ClickOutcome, BridgeError> {
            self.clicks
                .borrow_mut()
                .push(format!("0x{hwnd:x}:({screen_x},{screen_y})"));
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
            self.typed
                .borrow_mut()
                .push(format!("0x{hwnd:x}:{:?}:{keys:?}", text.unwrap_or("")));
            Ok(TypeOutcome {
                chars_typed: text.map_or(0, |s| s.chars().count()),
                keys_sent: keys.len(),
            })
        }
    }

    #[test]
    fn mcp_stdio_initialize_tools_list_and_call_framing() {
        let mut srv = McpBridgeServer::new(MockBackend::sample(), ProcessPolicy::default());
        let input = concat!(
            r#"{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2026-07-28","clientInfo":{"name":"vaskd","version":"0.5.0"}}}"#,
            "\n",
            r#"{"jsonrpc":"2.0","method":"notifications/initialized"}"#,
            "\n",
            r#"{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}"#,
            "\n",
            r#"{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"win_list_windows","arguments":{}}}"#,
            "\n",
        );

        let mut out = Vec::new();
        srv.serve(Cursor::new(input.as_bytes()), &mut out).unwrap();
        let output = String::from_utf8(out).unwrap();
        let lines: Vec<&str> = output.lines().collect();
        // Notification must not produce a response line -> exactly 3 responses.
        assert_eq!(lines.len(), 3);

        let init: Value = serde_json::from_str(lines[0]).unwrap();
        assert_eq!(init["result"]["protocolVersion"], "2026-07-28");
        assert_eq!(init["result"]["serverInfo"]["name"], "vask-win-bridge");

        let list: Value = serde_json::from_str(lines[1]).unwrap();
        let tools = list["result"]["tools"].as_array().unwrap();
        assert_eq!(tools.len(), 6);
        for t in tools {
            let name = t["name"].as_str().unwrap();
            let ann = &t["annotations"];
            match name {
                "win_list_windows" | "win_inspect_tree" | "win_screenshot" => {
                    assert_eq!(ann["readOnlyHint"], true);
                    assert_eq!(ann["destructiveHint"], false);
                    assert_eq!(ann["openWorldHint"], false);
                }
                "win_focus_window" | "win_click" | "win_type" => {
                    assert_eq!(ann["destructiveHint"], true);
                }
                other => panic!("unexpected tool {other}"),
            }
        }

        let call_list: Value = serde_json::from_str(lines[2]).unwrap();
        let windows = call_list["result"]["structuredContent"]["windows"]
            .as_array()
            .unwrap();
        // powershell.exe, CredentialUIBroker.exe, 1Password.exe must be hidden!
        assert_eq!(windows.len(), 2);
        assert_eq!(call_list["result"]["structuredContent"]["filteredCount"], 3);
    }

    #[test]
    fn blocklist_enforced_unconditionally_across_all_tools_and_is_password_redacted() {
        let mut srv = McpBridgeServer::new(
            MockBackend::sample(),
            ProcessPolicy::from_allowlist_csv(Some("notepad.exe, powershell.exe")),
        );

        // Initialize session before tools/call.
        let init_req = json!({
            "jsonrpc": "2.0",
            "id": 1,
            "method": "initialize",
            "params": { "protocolVersion": "2026-07-28" }
        });
        assert!(
            srv.handle_raw_line(&init_req.to_string())
                .unwrap()
                .error
                .is_none()
        );

        // Even though powershell.exe was passed in --allow-processes, ALL operations against it must fail.
        for (tool, args) in [
            ("win_inspect_tree", json!({"hwnd": "0x2002"})),
            ("win_screenshot", json!({"hwnd": "0x2002"})),
            ("win_focus_window", json!({"hwnd": "0x2002"})),
            ("win_click", json!({"hwnd": "0x2002", "x": 10, "y": 10})),
            ("win_type", json!({"hwnd": "0x2002", "text": "whoami"})),
            ("win_inspect_tree", json!({"hwnd": "0x3003"})), // CredentialUIBroker.exe
            ("win_click", json!({"hwnd": "0x4004", "x": 10, "y": 10})), // 1Password.exe
            ("win_inspect_tree", json!({"hwnd": "0x5005"})), // calc.exe not in allowlist
        ] {
            let req = json!({
                "jsonrpc": "2.0",
                "id": 10,
                "method": "tools/call",
                "params": { "name": tool, "arguments": args }
            });
            let resp = srv.handle_raw_line(&req.to_string()).unwrap();
            let result = resp.result.unwrap();
            assert_eq!(result["isError"], true, "expected {tool} to be denied");
        }

        // Notepad is allowed: inspect tree redacts IsPassword, caches element, and supports click + screenshot + type.
        let inspect_req = json!({
            "jsonrpc": "2.0",
            "id": 11,
            "method": "tools/call",
            "params": { "name": "win_inspect_tree", "arguments": { "hwnd": "0x1001" } }
        });
        let inspect_resp = srv.handle_raw_line(&inspect_req.to_string()).unwrap();
        let inspect_str = serde_json::to_string(&inspect_resp).unwrap();
        assert!(!inspect_str.contains("raw-password-should-not-leak"));
        assert!(inspect_str.contains("[REDACTED]"));

        // Click cached elementId el_0 on notepad.
        let click_req = json!({
            "jsonrpc": "2.0",
            "id": 12,
            "method": "tools/call",
            "params": { "name": "win_click", "arguments": { "hwnd": "0x1001", "elementId": "el_0" } }
        });
        let click_resp = srv.handle_raw_line(&click_req.to_string()).unwrap();
        assert_eq!(click_resp.result.unwrap()["isError"], false);

        // Out-of-bounds window-relative click must be rejected.
        let oob_req = json!({
            "jsonrpc": "2.0",
            "id": 13,
            "method": "tools/call",
            "params": { "name": "win_click", "arguments": { "hwnd": "0x1001", "x": 9999, "y": 10 } }
        });
        let oob_resp = srv.handle_raw_line(&oob_req.to_string()).unwrap();
        assert_eq!(oob_resp.result.unwrap()["isError"], true);

        // Screenshot stays well under 64 KiB MCP output budget.
        let shot_req = json!({
            "jsonrpc": "2.0",
            "id": 14,
            "method": "tools/call",
            "params": { "name": "win_screenshot", "arguments": { "hwnd": "0x1001" } }
        });
        let shot_resp = srv.handle_raw_line(&shot_req.to_string()).unwrap();
        let serialized_shot = serde_json::to_string(&shot_resp).unwrap();
        assert!(serialized_shot.len() < 64 * 1024);
        assert_eq!(shot_resp.result.unwrap()["isError"], false);

        // Shell-escape key combo must be rejected by win_type.
        let key_req = json!({
            "jsonrpc": "2.0",
            "id": 15,
            "method": "tools/call",
            "params": { "name": "win_type", "arguments": { "hwnd": "0x1001", "keys": ["Win+R"] } }
        });
        let key_resp = srv.handle_raw_line(&key_req.to_string()).unwrap();
        assert_eq!(key_resp.result.unwrap()["isError"], true);
    }

    #[test]
    fn malformed_json_returns_parse_error_without_panicking() {
        let mut srv = McpBridgeServer::new(MockBackend::sample(), ProcessPolicy::default());
        let resp = srv.handle_raw_line("{not valid json").unwrap();
        assert_eq!(resp.error.unwrap().code, -32700);
    }

    #[test]
    fn uninitialized_calls_invalid_utf8_and_bad_param_types_are_rejected() {
        let mut srv = McpBridgeServer::new(MockBackend::sample(), ProcessPolicy::default());

        // tools/list before initialize must fail with -32002.
        let uninit = srv
            .handle_raw_line(r#"{"jsonrpc":"2.0","id":1,"method":"tools/list"}"#)
            .unwrap();
        assert_eq!(uninit.error.unwrap().code, -32002);

        // Missing method preserves valid request id in -32600 response.
        let bad_req = srv.handle_raw_line(r#"{"jsonrpc":"2.0","id":42}"#).unwrap();
        assert_eq!(bad_req.id, json!(42));
        assert_eq!(bad_req.error.unwrap().code, -32600);

        // Invalid UTF-8 frame over stdio returns -32700 parse error.
        let mut out = Vec::new();
        let raw_bad_utf8: &[u8] = b"{\"jsonrpc\":\"2.0\",\"id\":1,\xff}\n";
        srv.serve(Cursor::new(raw_bad_utf8), &mut out).unwrap();
        let line = String::from_utf8(out).unwrap();
        let parsed: Value = serde_json::from_str(line.trim()).unwrap();
        assert_eq!(parsed["error"]["code"], -32700);

        // Initialize then test wrong argument types.
        srv.handle_raw_line(r#"{"jsonrpc":"2.0","id":2,"method":"initialize"}"#);
        let bad_type = srv
            .handle_raw_line(
                r#"{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"win_inspect_tree","arguments":{"hwnd":"0x1001","maxDepth":"six"}}}"#,
            )
            .unwrap();
        assert_eq!(bad_type.result.unwrap()["isError"], true);
    }

    fn server_with_notepad_at(bounds: Rect) -> McpBridgeServer<MockBackend> {
        let mut backend = MockBackend::sample();
        backend.windows[0].bounds = bounds;
        let mut srv = McpBridgeServer::new(backend, ProcessPolicy::default());
        srv.handle_raw_line(r#"{"jsonrpc":"2.0","id":1,"method":"initialize"}"#);
        srv
    }

    fn call(srv: &mut McpBridgeServer<MockBackend>, name: &str, args: Value) -> Value {
        let req = json!({
            "jsonrpc": "2.0",
            "id": 2,
            "method": "tools/call",
            "params": { "name": name, "arguments": args }
        });
        srv.handle_raw_line(&req.to_string())
            .unwrap()
            .result
            .unwrap()
    }

    #[test]
    fn window_relative_clicks_map_to_negative_virtual_screen_coordinates() {
        // A monitor left of and above the primary one.
        let mut srv = server_with_notepad_at(Rect {
            x: -1920,
            y: -200,
            width: 800,
            height: 600,
        });
        for (x, y) in [(0, 0), (799, 599)] {
            let res = call(
                &mut srv,
                "win_click",
                json!({"hwnd": "0x1001", "x": x, "y": y}),
            );
            assert_eq!(res["isError"], false, "({x}, {y})");
        }
        assert_eq!(
            *srv.backend.clicks.borrow(),
            ["0x1001:(-1920,-200)", "0x1001:(-1121,399)"]
        );
    }

    #[test]
    fn out_of_bounds_clicks_are_rejected_not_clamped() {
        let mut srv = server_with_notepad_at(Rect {
            x: -400,
            y: -300,
            width: 800,
            height: 600,
        });
        for (x, y) in [
            (-1, 0),
            (0, -1),
            (800, 0),
            (0, 600),
            (i64::MAX, 0),
            (0, i64::MAX),
            (i64::MIN, 0),
            (0, i64::MIN),
        ] {
            let res = call(
                &mut srv,
                "win_click",
                json!({"hwnd": "0x1001", "x": x, "y": y}),
            );
            assert_eq!(res["isError"], true, "({x}, {y})");
        }
        assert!(srv.backend.clicks.borrow().is_empty());
    }

    #[test]
    fn element_center_is_checked_against_window_edges() {
        // The mock "Save" button (el_0) is centered at (160, 145).
        for (x, y, allowed) in [
            (160, 145, true),  // on the left/top edge
            (61, 96, true),    // last pixel inside right/bottom
            (161, 145, false), // left of the window
            (160, 146, false), // above the window
            (60, 96, false),   // on the exclusive right edge
            (61, 95, false),   // on the exclusive bottom edge
        ] {
            let mut srv = server_with_notepad_at(Rect {
                x,
                y,
                width: 100,
                height: 50,
            });
            let tree = call(&mut srv, "win_inspect_tree", json!({"hwnd": "0x1001"}));
            assert_eq!(tree["isError"], false, "window at ({x}, {y})");
            let res = call(
                &mut srv,
                "win_click",
                json!({"hwnd": "0x1001", "elementId": "el_0"}),
            );
            assert_eq!(res["isError"], !allowed, "window at ({x}, {y})");
            let clicks = srv.backend.clicks.borrow();
            if allowed {
                assert_eq!(*clicks, ["0x1001:el_0"]);
            } else {
                assert!(clicks.is_empty(), "unexpected click at ({x}, {y})");
            }
        }
    }
}
