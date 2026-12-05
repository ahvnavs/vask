use serde::{Deserialize, Serialize};
use serde_json::json;
use std::fmt;

// Standard JSON-RPC 2.0 error codes.
pub const CODE_PARSE_ERROR: i32 = -32700;
pub const CODE_INVALID_REQUEST: i32 = -32600;
pub const CODE_METHOD_NOT_FOUND: i32 = -32601;
pub const CODE_INVALID_PARAMS: i32 = -32602;
pub const CODE_INTERNAL_ERROR: i32 = -32603;

// vask domain JSON-RPC 2.0 error codes defined in docs/SPEC-IPC.md.
pub const CODE_PROTOCOL_MISMATCH: i32 = -32001;
pub const CODE_UNAUTHORIZED_PEER: i32 = -32002;
pub const CODE_VAULT_LOCKED: i32 = -32003;
pub const CODE_SESSION_NOT_FOUND: i32 = -32004;
pub const CODE_INVALID_CURSOR: i32 = -32005;
pub const CODE_QUEUE_FULL: i32 = -32006;
pub const CODE_PROVIDER_FAILED: i32 = -32010;
pub const CODE_POLICY_DENIED: i32 = -32011;
pub const CODE_SANDBOX_UNAVAILABLE: i32 = -32020;
pub const CODE_SANDBOX_PATH_DENIED: i32 = -32021;
pub const CODE_PATCH_CONFLICT: i32 = -32022;
pub const CODE_EXEC_CANCELLED: i32 = -32023;
pub const CODE_TIMEOUT: i32 = -32024;
pub const CODE_FRAME_TOO_LARGE: i32 = -32025;

pub const ERR_NAME_PARSE_ERROR: &str = "PARSE_ERROR";
pub const ERR_NAME_INVALID_REQUEST: &str = "INVALID_REQUEST";
pub const ERR_NAME_METHOD_NOT_FOUND: &str = "METHOD_NOT_FOUND";
pub const ERR_NAME_INVALID_PARAMS: &str = "INVALID_PARAMS";
pub const ERR_NAME_INTERNAL_ERROR: &str = "INTERNAL_ERROR";
pub const ERR_NAME_PROTOCOL_MISMATCH: &str = "ERR_PROTOCOL_MISMATCH";
pub const ERR_NAME_UNAUTHORIZED_PEER: &str = "ERR_UNAUTHORIZED_PEER";
pub const ERR_NAME_VAULT_LOCKED: &str = "ERR_VAULT_LOCKED";
pub const ERR_NAME_SESSION_NOT_FOUND: &str = "ERR_SESSION_NOT_FOUND";
pub const ERR_NAME_INVALID_CURSOR: &str = "ERR_INVALID_CURSOR";
pub const ERR_NAME_QUEUE_FULL: &str = "ERR_QUEUE_FULL";
pub const ERR_NAME_PROVIDER_FAILED: &str = "ERR_PROVIDER_FAILED";
pub const ERR_NAME_POLICY_DENIED: &str = "ERR_POLICY_DENIED";
pub const ERR_NAME_SANDBOX_UNAVAILABLE: &str = "ERR_SANDBOX_UNAVAILABLE";
pub const ERR_NAME_SANDBOX_PATH_DENIED: &str = "ERR_SANDBOX_PATH_DENIED";
pub const ERR_NAME_PATCH_CONFLICT: &str = "ERR_PATCH_CONFLICT";
pub const ERR_NAME_EXEC_CANCELLED: &str = "ERR_EXEC_CANCELLED";
pub const ERR_NAME_TIMEOUT: &str = "ERR_TIMEOUT";
pub const ERR_NAME_FRAME_TOO_LARGE: &str = "ERR_FRAME_TOO_LARGE";

pub fn error_name_for_code(code: i32) -> Option<&'static str> {
    match code {
        CODE_PARSE_ERROR => Some(ERR_NAME_PARSE_ERROR),
        CODE_INVALID_REQUEST => Some(ERR_NAME_INVALID_REQUEST),
        CODE_METHOD_NOT_FOUND => Some(ERR_NAME_METHOD_NOT_FOUND),
        CODE_INVALID_PARAMS => Some(ERR_NAME_INVALID_PARAMS),
        CODE_INTERNAL_ERROR => Some(ERR_NAME_INTERNAL_ERROR),
        CODE_PROTOCOL_MISMATCH => Some(ERR_NAME_PROTOCOL_MISMATCH),
        CODE_UNAUTHORIZED_PEER => Some(ERR_NAME_UNAUTHORIZED_PEER),
        CODE_VAULT_LOCKED => Some(ERR_NAME_VAULT_LOCKED),
        CODE_SESSION_NOT_FOUND => Some(ERR_NAME_SESSION_NOT_FOUND),
        CODE_INVALID_CURSOR => Some(ERR_NAME_INVALID_CURSOR),
        CODE_QUEUE_FULL => Some(ERR_NAME_QUEUE_FULL),
        CODE_PROVIDER_FAILED => Some(ERR_NAME_PROVIDER_FAILED),
        CODE_POLICY_DENIED => Some(ERR_NAME_POLICY_DENIED),
        CODE_SANDBOX_UNAVAILABLE => Some(ERR_NAME_SANDBOX_UNAVAILABLE),
        CODE_SANDBOX_PATH_DENIED => Some(ERR_NAME_SANDBOX_PATH_DENIED),
        CODE_PATCH_CONFLICT => Some(ERR_NAME_PATCH_CONFLICT),
        CODE_EXEC_CANCELLED => Some(ERR_NAME_EXEC_CANCELLED),
        CODE_TIMEOUT => Some(ERR_NAME_TIMEOUT),
        CODE_FRAME_TOO_LARGE => Some(ERR_NAME_FRAME_TOO_LARGE),
        _ => None,
    }
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct RpcError {
    pub code: i32,
    pub message: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub data: Option<serde_json::Value>,
}

impl RpcError {
    pub fn new(code: i32, message: impl Into<String>) -> Self {
        let data = error_name_for_code(code).map(|name| json!({ "errorName": name }));
        Self {
            code,
            message: message.into(),
            data,
        }
    }

    pub fn with_data(code: i32, message: impl Into<String>, data: serde_json::Value) -> Self {
        Self {
            code,
            message: message.into(),
            data: Some(data),
        }
    }

    pub fn error_name(&self) -> Option<&str> {
        self.data
            .as_ref()
            .and_then(|v| v.get("errorName"))
            .and_then(|v| v.as_str())
    }
}

impl fmt::Display for RpcError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "json-rpc error {}: {}", self.code, self.message)
    }
}

impl std::error::Error for RpcError {}
