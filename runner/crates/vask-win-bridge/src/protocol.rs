//! MCP JSON-RPC 2.0 protocol types and tool schema definitions (`2026-07-28`).

use serde::{Deserialize, Serialize};
use serde_json::{Value, json};

pub const PROTOCOL_VERSION: &str = "2026-07-28";
pub const SUPPORTED_PROTOCOL_VERSIONS: &[&str] =
    &["2026-07-28", "2025-11-25", "2025-06-18", "2025-03-26"];

pub const MAX_TEXT_INPUT_CHARS: usize = 4096;

#[derive(Debug, Clone, Deserialize)]
pub struct JsonRpcRequest {
    pub jsonrpc: String,
    #[serde(default)]
    pub id: Option<Value>,
    pub method: String,
    #[serde(default)]
    pub params: Option<Value>,
}

#[derive(Debug, Clone, Serialize)]
pub struct JsonRpcResponse {
    pub jsonrpc: &'static str,
    pub id: Value,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub result: Option<Value>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub error: Option<JsonRpcError>,
}

#[derive(Debug, Clone, Serialize)]
pub struct JsonRpcError {
    pub code: i64,
    pub message: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub data: Option<Value>,
}

impl JsonRpcResponse {
    pub fn ok(id: Value, result: Value) -> Self {
        Self {
            jsonrpc: "2.0",
            id,
            result: Some(result),
            error: None,
        }
    }

    pub fn err(id: Value, code: i64, message: impl Into<String>) -> Self {
        Self {
            jsonrpc: "2.0",
            id,
            result: None,
            error: Some(JsonRpcError {
                code,
                message: message.into(),
                data: None,
            }),
        }
    }
}

#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ToolAnnotations {
    pub title: &'static str,
    pub read_only_hint: bool,
    pub destructive_hint: bool,
    pub idempotent_hint: bool,
    pub open_world_hint: bool,
}

#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ToolDefinition {
    pub name: &'static str,
    pub title: &'static str,
    pub description: &'static str,
    pub input_schema: Value,
    pub annotations: ToolAnnotations,
}

#[derive(Debug, Clone, Serialize)]
#[serde(tag = "type", rename_all = "camelCase")]
pub enum ToolContent {
    Text {
        text: String,
    },
    Image {
        data: String,
        #[serde(rename = "mimeType")]
        mime_type: String,
    },
}

#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct CallToolResult {
    pub content: Vec<ToolContent>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub structured_content: Option<Value>,
    pub is_error: bool,
}

impl CallToolResult {
    pub fn text_ok(text: impl Into<String>, structured: Value) -> Self {
        Self {
            content: vec![ToolContent::Text { text: text.into() }],
            structured_content: Some(structured),
            is_error: false,
        }
    }

    pub fn error(message: impl Into<String>) -> Self {
        let msg = message.into();
        Self {
            content: vec![ToolContent::Text { text: msg.clone() }],
            structured_content: Some(json!({ "error": msg })),
            is_error: true,
        }
    }
}

/// Negotiates MCP protocol version against client's requested version.
pub fn negotiate_protocol_version(requested: Option<&str>) -> &'static str {
    if let Some(req) = requested {
        for &supported in SUPPORTED_PROTOCOL_VERSIONS {
            if supported == req {
                return supported;
            }
        }
    }
    PROTOCOL_VERSION
}

/// Parses an HWND argument accepted as decimal integer (`4660`), decimal string (`"4660"`),
/// or hex string (`"0x1234"`).
pub fn parse_hwnd_value(val: &Value) -> Result<u64, String> {
    match val {
        Value::Number(n) => n
            .as_u64()
            .filter(|&v| v != 0)
            .ok_or_else(|| "hwnd must be a positive integer".to_string()),
        Value::String(s) => {
            let t = s.trim();
            if t.is_empty() {
                return Err("hwnd must not be empty".to_string());
            }
            let parsed = if let Some(hex) = t.strip_prefix("0x").or_else(|| t.strip_prefix("0X")) {
                u64::from_str_radix(hex, 16).map_err(|e| format!("invalid hex hwnd {s:?}: {e}"))?
            } else {
                t.parse::<u64>()
                    .map_err(|e| format!("invalid decimal hwnd {s:?}: {e}"))?
            };
            if parsed == 0 {
                return Err("hwnd must be non-zero".to_string());
            }
            Ok(parsed)
        }
        _ => Err("hwnd must be a hex/decimal string or positive integer".to_string()),
    }
}

/// Formats an HWND consistently as a `0x`-prefixed hex string.
pub fn format_hwnd(hwnd: u64) -> String {
    format!("0x{hwnd:x}")
}

/// Returns the 6 MCP tool definitions exposed by `vask-win-bridge`.
pub fn bridge_tools() -> Vec<ToolDefinition> {
    vec![
        ToolDefinition {
            name: "win_list_windows",
            title: "List Windows Desktop Windows",
            description: "List visible top-level Windows desktop windows (excluding blocklisted shell/elevation/credential processes) with hwnd, title, processName, pid, and bounding rect.",
            input_schema: json!({
                "type": "object",
                "properties": {
                    "includeMinimized": {
                        "type": "boolean",
                        "description": "Include minimized top-level windows (default false)"
                    }
                }
            }),
            annotations: ToolAnnotations {
                title: "List Windows Desktop Windows",
                read_only_hint: true,
                destructive_hint: false,
                idempotent_hint: true,
                open_world_hint: false,
            },
        },
        ToolDefinition {
            name: "win_inspect_tree",
            title: "Inspect Windows UI Automation Tree",
            description: "Inspect the bounded Windows UI Automation control tree of an allowed hwnd. Password fields (IsPassword=true) are always redacted.",
            input_schema: json!({
                "type": "object",
                "properties": {
                    "hwnd": {
                        "type": ["string", "integer"],
                        "description": "Target window handle (hex string e.g. '0x1234' or decimal)"
                    },
                    "maxDepth": {
                        "type": "integer",
                        "description": "Maximum UI tree depth (default 6, max 12)"
                    },
                    "maxNodes": {
                        "type": "integer",
                        "description": "Maximum UI elements returned (default 200, max 500)"
                    }
                },
                "required": ["hwnd"]
            }),
            annotations: ToolAnnotations {
                title: "Inspect Windows UI Automation Tree",
                read_only_hint: true,
                destructive_hint: false,
                idempotent_hint: true,
                open_world_hint: false,
            },
        },
        ToolDefinition {
            name: "win_screenshot",
            title: "Capture Bounded Window Screenshot",
            description: "Capture a bounded PNG screenshot of an allowed hwnd, downscaled to stay well under the 64 KiB MCP output budget.",
            input_schema: json!({
                "type": "object",
                "properties": {
                    "hwnd": {
                        "type": ["string", "integer"],
                        "description": "Target window handle"
                    },
                    "maxWidth": {
                        "type": "integer",
                        "description": "Maximum image width in pixels (default/cap 1024)"
                    },
                    "maxHeight": {
                        "type": "integer",
                        "description": "Maximum image height in pixels (default/cap 1024)"
                    },
                    "maxBytes": {
                        "type": "integer",
                        "description": "Maximum raw PNG byte size (default 20480, hard cap 24576)"
                    }
                },
                "required": ["hwnd"]
            }),
            annotations: ToolAnnotations {
                title: "Capture Bounded Window Screenshot",
                read_only_hint: true,
                destructive_hint: false,
                idempotent_hint: true,
                open_world_hint: false,
            },
        },
        ToolDefinition {
            name: "win_focus_window",
            title: "Focus Windows Desktop Window",
            description: "Restore and bring an allowed Windows desktop window to the foreground.",
            input_schema: json!({
                "type": "object",
                "properties": {
                    "hwnd": {
                        "type": ["string", "integer"],
                        "description": "Target window handle"
                    }
                },
                "required": ["hwnd"]
            }),
            annotations: ToolAnnotations {
                title: "Focus Windows Desktop Window",
                read_only_hint: false,
                destructive_hint: true,
                idempotent_hint: true,
                open_world_hint: false,
            },
        },
        ToolDefinition {
            name: "win_click",
            title: "Click Windows UI Element or Point",
            description: "Click a structured UI Automation elementId (preferred, via InvokePattern or element center) or explicit window-relative (x, y) coordinates inside an allowed hwnd.",
            input_schema: json!({
                "type": "object",
                "properties": {
                    "hwnd": {
                        "type": ["string", "integer"],
                        "description": "Target window handle"
                    },
                    "elementId": {
                        "type": "string",
                        "description": "Element ID from a prior win_inspect_tree call"
                    },
                    "x": {
                        "type": "integer",
                        "description": "Window-relative X coordinate in pixels (used when elementId is omitted)"
                    },
                    "y": {
                        "type": "integer",
                        "description": "Window-relative Y coordinate in pixels (used when elementId is omitted)"
                    },
                    "button": {
                        "type": "string",
                        "enum": ["left", "right", "middle"],
                        "description": "Mouse button (default left)"
                    },
                    "doubleClick": {
                        "type": "boolean",
                        "description": "Send a double-click (default false)"
                    }
                },
                "required": ["hwnd"]
            }),
            annotations: ToolAnnotations {
                title: "Click Windows UI Element or Point",
                read_only_hint: false,
                destructive_hint: true,
                idempotent_hint: false,
                open_world_hint: false,
            },
        },
        ToolDefinition {
            name: "win_type",
            title: "Type Text or Keys into Window",
            description: "Type text or bounded key combinations into a focused allowed Windows desktop window. Shell-escape chords (e.g. Win+R, Ctrl+Shift+Esc) are blocked.",
            input_schema: json!({
                "type": "object",
                "properties": {
                    "hwnd": {
                        "type": ["string", "integer"],
                        "description": "Target window handle"
                    },
                    "text": {
                        "type": "string",
                        "description": "Text string to type (max 4096 chars)"
                    },
                    "keys": {
                        "type": "array",
                        "items": { "type": "string" },
                        "description": "Optional sequence of key names or chords (e.g. ['Enter'], ['Ctrl+S'])"
                    }
                },
                "required": ["hwnd"]
            }),
            annotations: ToolAnnotations {
                title: "Type Text or Keys into Window",
                read_only_hint: false,
                destructive_hint: true,
                idempotent_hint: false,
                open_world_hint: false,
            },
        },
    ]
}
