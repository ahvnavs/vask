use crate::ipc::errors::{
    CODE_FRAME_TOO_LARGE, CODE_INVALID_REQUEST, CODE_PARSE_ERROR, ERR_NAME_FRAME_TOO_LARGE,
    RpcError,
};
use crate::ipc::id::RpcId;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::io::{self, BufRead, Write};

pub const JSONRPC_VERSION: &str = "2.0";
pub const PROTOCOL_VERSION: &str = "1.0";
pub const MAX_FRAME_BYTES: usize = 16 * 1024 * 1024;
pub const MAX_OUTPUT_CHUNK_BYTES: usize = 64 * 1024;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum FrameKind {
    Request,
    Notification,
    Response,
    ErrorResponse,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct Frame {
    pub jsonrpc: String,
    #[serde(default, skip_serializing_if = "RpcId::is_absent")]
    pub id: RpcId,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub method: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub params: Option<Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub result: Option<Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub error: Option<RpcError>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum FrameError {
    TooLarge,
    Parse(String),
    Invalid {
        id: RpcId,
        message: String,
    },
    Io {
        kind: io::ErrorKind,
        message: String,
    },
}

impl FrameError {
    pub fn invalid(message: impl Into<String>) -> Self {
        Self::Invalid {
            id: RpcId::Null,
            message: message.into(),
        }
    }

    pub fn invalid_with_id(id: RpcId, message: impl Into<String>) -> Self {
        Self::Invalid {
            id,
            message: message.into(),
        }
    }

    pub fn response_id(&self) -> RpcId {
        match self {
            Self::Invalid { id, .. } if id.is_present() => id.clone(),
            _ => RpcId::Null,
        }
    }

    pub fn to_rpc_error(&self) -> RpcError {
        match self {
            Self::TooLarge => RpcError::with_data(
                CODE_FRAME_TOO_LARGE,
                format!("IPC frame exceeded {MAX_FRAME_BYTES} byte limit"),
                json!({
                    "errorName": ERR_NAME_FRAME_TOO_LARGE,
                    "maxBytes": MAX_FRAME_BYTES,
                }),
            ),
            Self::Parse(msg) => RpcError::new(CODE_PARSE_ERROR, format!("Parse error: {msg}")),
            Self::Invalid { message, .. } => {
                RpcError::new(CODE_INVALID_REQUEST, format!("Invalid Request: {message}"))
            }
            Self::Io { message, .. } => {
                RpcError::new(CODE_PARSE_ERROR, format!("I/O error: {message}"))
            }
        }
    }
}

impl Frame {
    pub fn request(
        id: RpcId,
        method: impl Into<String>,
        params: Option<Value>,
    ) -> Result<Self, FrameError> {
        if !id.is_present() || id.is_null() {
            return Err(FrameError::invalid(
                "request id must be non-null int64 or string",
            ));
        }
        let method = method.into();
        if method.is_empty() {
            return Err(FrameError::invalid("request method must not be empty"));
        }
        Ok(Self {
            jsonrpc: JSONRPC_VERSION.to_string(),
            id,
            method: Some(method),
            params,
            result: None,
            error: None,
        })
    }

    pub fn notification(
        method: impl Into<String>,
        params: Option<Value>,
    ) -> Result<Self, FrameError> {
        let method = method.into();
        if method.is_empty() {
            return Err(FrameError::invalid("notification method must not be empty"));
        }
        Ok(Self {
            jsonrpc: JSONRPC_VERSION.to_string(),
            id: RpcId::Absent,
            method: Some(method),
            params,
            result: None,
            error: None,
        })
    }

    pub fn response(id: RpcId, result: Value) -> Result<Self, FrameError> {
        if !id.is_present() || id.is_null() {
            return Err(FrameError::invalid("success response id must be non-null"));
        }
        Ok(Self {
            jsonrpc: JSONRPC_VERSION.to_string(),
            id,
            method: None,
            params: None,
            result: Some(result),
            error: None,
        })
    }

    pub fn error_response(id: RpcId, error: RpcError) -> Result<Self, FrameError> {
        if !id.is_present() {
            return Err(FrameError::invalid(
                "error response id must be present (may be null)",
            ));
        }
        Ok(Self {
            jsonrpc: JSONRPC_VERSION.to_string(),
            id,
            method: None,
            params: None,
            result: None,
            error: Some(error),
        })
    }

    pub fn classify(&self) -> Result<FrameKind, FrameError> {
        let err_id = if self.id.is_present() && !self.id.is_null() {
            self.id.clone()
        } else {
            RpcId::Null
        };

        if self.jsonrpc != JSONRPC_VERSION {
            return Err(FrameError::invalid_with_id(
                err_id,
                format!("jsonrpc must be {JSONRPC_VERSION:?}"),
            ));
        }

        if let Some(method) = &self.method {
            if method.is_empty() {
                return Err(FrameError::invalid_with_id(
                    err_id,
                    "method must not be empty",
                ));
            }
            if self.result.is_some() || self.error.is_some() {
                return Err(FrameError::invalid_with_id(
                    err_id,
                    "request or notification cannot carry result or error",
                ));
            }
            return match self.id {
                RpcId::Absent => Ok(FrameKind::Notification),
                RpcId::Null => Err(FrameError::invalid("request id cannot be null")),
                RpcId::Int(_) | RpcId::Str(_) => Ok(FrameKind::Request),
            };
        }

        if self.params.is_some() {
            return Err(FrameError::invalid_with_id(
                err_id,
                "response cannot carry params",
            ));
        }
        if !self.id.is_present() {
            return Err(FrameError::invalid("response must carry id"));
        }
        match (&self.result, &self.error) {
            (Some(_), None) => {
                if self.id.is_null() {
                    return Err(FrameError::invalid("success response id cannot be null"));
                }
                Ok(FrameKind::Response)
            }
            (None, Some(_)) => Ok(FrameKind::ErrorResponse),
            _ => Err(FrameError::invalid_with_id(
                err_id,
                "response must carry exactly one of result or error",
            )),
        }
    }
}

pub fn decode_frame_bytes(raw: &[u8]) -> Result<(Frame, FrameKind), FrameError> {
    if raw.len() > MAX_FRAME_BYTES {
        return Err(FrameError::TooLarge);
    }

    // Parse raw JSON syntax first so malformed JSON maps to -32700 (PARSE_ERROR)
    // while structurally invalid JSON values map to -32600 (INVALID_REQUEST).
    let val: Value = serde_json::from_slice(raw).map_err(|e| FrameError::Parse(e.to_string()))?;

    let Some(obj) = val.as_object() else {
        return Err(FrameError::invalid("frame must be a JSON object"));
    };

    let fallback_id = extract_valid_error_id(obj.get("id"));

    if obj.contains_key("result") && obj.contains_key("error") {
        return Err(FrameError::invalid_with_id(
            fallback_id,
            "response must carry exactly one of result or error",
        ));
    }
    if matches!(obj.get("result"), Some(Value::Null)) {
        return Err(FrameError::invalid_with_id(
            fallback_id,
            "response result must not be null",
        ));
    }

    let frame: Frame = serde_json::from_value(val)
        .map_err(|e| FrameError::invalid_with_id(fallback_id, e.to_string()))?;
    let kind = frame.classify()?;
    Ok((frame, kind))
}

fn extract_valid_error_id(raw_id: Option<&Value>) -> RpcId {
    match raw_id {
        Some(v) => match serde_json::from_value::<RpcId>(v.clone()) {
            Ok(id @ (RpcId::Int(_) | RpcId::Str(_))) => id,
            _ => RpcId::Null,
        },
        None => RpcId::Null,
    }
}

pub fn encode_ndjson_line(frame: &Frame) -> Result<Vec<u8>, FrameError> {
    frame.classify()?;
    let mut bytes = serde_json::to_vec(frame).map_err(|e| FrameError::invalid(e.to_string()))?;
    if bytes.contains(&b'\n') || bytes.contains(&b'\r') {
        return Err(FrameError::invalid("unescaped newline in JSON payload"));
    }
    if bytes.len() + 1 > MAX_FRAME_BYTES {
        return Err(FrameError::TooLarge);
    }
    bytes.push(b'\n');
    Ok(bytes)
}

/// Reads a single bounded NDJSON line (up to `MAX_FRAME_BYTES`), skipping blank lines.
/// Returns `Ok(None)` cleanly on EOF.
pub fn read_ndjson_frame<R: BufRead>(
    reader: &mut R,
) -> Result<Option<(Frame, FrameKind)>, FrameError> {
    loop {
        let mut buf = Vec::new();
        let mut oversized = false;

        loop {
            let chunk = match reader.fill_buf() {
                Ok(c) => c,
                Err(e) if e.kind() == io::ErrorKind::Interrupted => continue,
                Err(e) => {
                    return Err(FrameError::Io {
                        kind: e.kind(),
                        message: e.to_string(),
                    });
                }
            };
            if chunk.is_empty() {
                if buf.is_empty() && !oversized {
                    return Ok(None);
                }
                break;
            }

            if let Some(pos) = chunk.iter().position(|&b| b == b'\n') {
                if !oversized {
                    if buf.len() + pos > MAX_FRAME_BYTES {
                        oversized = true;
                    } else {
                        buf.extend_from_slice(&chunk[..pos]);
                    }
                }
                reader.consume(pos + 1);
                break;
            } else {
                let len = chunk.len();
                if !oversized {
                    if buf.len() + len > MAX_FRAME_BYTES {
                        oversized = true;
                        buf.clear();
                    } else {
                        buf.extend_from_slice(chunk);
                    }
                }
                reader.consume(len);
            }
        }

        if oversized {
            return Err(FrameError::TooLarge);
        }
        if buf.ends_with(b"\r") {
            buf.pop();
        }
        if buf.iter().all(|b| b.is_ascii_whitespace()) {
            continue;
        }
        return decode_frame_bytes(&buf).map(Some);
    }
}

pub fn write_ndjson_frame<W: Write>(writer: &mut W, frame: &Frame) -> io::Result<()> {
    let line = encode_ndjson_line(frame)
        .map_err(|e| io::Error::new(io::ErrorKind::InvalidData, format!("{e:?}")))?;
    writer.write_all(&line)?;
    writer.flush()
}
