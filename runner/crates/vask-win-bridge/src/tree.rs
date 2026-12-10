//! Cross-platform UI Automation tree types, bounds, password redaction, and element cache.

use serde::{Deserialize, Serialize};
use std::collections::{HashMap, VecDeque};

pub const DEFAULT_MAX_DEPTH: usize = 6;
pub const MAX_ALLOWED_DEPTH: usize = 12;
pub const DEFAULT_MAX_NODES: usize = 200;
pub const MAX_ALLOWED_NODES: usize = 500;
pub const MAX_FIELD_BYTES: usize = 512;
pub const MAX_CACHED_WINDOWS: usize = 16;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Rect {
    pub x: i32,
    pub y: i32,
    pub width: i32,
    pub height: i32,
}

impl Rect {
    pub fn center(self) -> (i32, i32) {
        (
            self.x.saturating_add(self.width / 2),
            self.y.saturating_add(self.height / 2),
        )
    }

    pub fn is_valid(self) -> bool {
        self.width > 0 && self.height > 0
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct UiNode {
    pub element_id: String,
    pub control_type: String,
    pub name: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub automation_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub value: Option<String>,
    pub is_password: bool,
    pub is_enabled: bool,
    pub supports_invoke: bool,
    pub bounds: Rect,
    #[serde(skip_serializing_if = "Vec::is_empty", default)]
    pub children: Vec<UiNode>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct TreeLimits {
    pub max_depth: usize,
    pub max_nodes: usize,
}

impl TreeLimits {
    pub fn clamped(max_depth: Option<usize>, max_nodes: Option<usize>) -> Self {
        let depth = max_depth
            .unwrap_or(DEFAULT_MAX_DEPTH)
            .clamp(1, MAX_ALLOWED_DEPTH);
        let nodes = max_nodes
            .unwrap_or(DEFAULT_MAX_NODES)
            .clamp(1, MAX_ALLOWED_NODES);
        Self {
            max_depth: depth,
            max_nodes: nodes,
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CachedElement {
    pub element_id: String,
    pub hwnd: u64,
    pub pid: u32,
    pub process_name: String,
    pub tree_path: Vec<usize>,
    pub bounds: Rect,
    pub control_type: String,
    pub name: String,
    pub is_password: bool,
    pub supports_invoke: bool,
}

#[derive(Debug, Default)]
pub struct ElementCache {
    order: VecDeque<u64>,
    by_hwnd: HashMap<u64, HashMap<String, CachedElement>>,
}

impl ElementCache {
    pub fn store_window_elements(&mut self, hwnd: u64, elements: Vec<CachedElement>) {
        if !self.by_hwnd.contains_key(&hwnd) {
            while self.order.len() >= MAX_CACHED_WINDOWS {
                if let Some(oldest) = self.order.pop_front() {
                    self.by_hwnd.remove(&oldest);
                }
            }
            self.order.push_back(hwnd);
        }
        let map = elements
            .into_iter()
            .map(|el| (el.element_id.clone(), el))
            .collect();
        self.by_hwnd.insert(hwnd, map);
    }

    pub fn get(&self, hwnd: u64, element_id: &str) -> Option<&CachedElement> {
        self.by_hwnd.get(&hwnd)?.get(element_id)
    }
}

/// Truncates a string to at most `max_bytes` on a UTF-8 char boundary.
pub fn truncate_utf8(s: &str, max_bytes: usize) -> String {
    if s.len() <= max_bytes {
        return s.to_string();
    }
    let suffix = if max_bytes >= 3 { "..." } else { "" };
    let mut end = max_bytes - suffix.len();
    while !s.is_char_boundary(end) {
        end -= 1;
    }
    let mut out = s[..end].to_string();
    out.push_str(suffix);
    out
}

/// Sanitizes a UI node recursively: unconditionally masks password values and bounds strings.
pub fn sanitize_node(node: &mut UiNode) {
    node.name = truncate_utf8(&node.name, MAX_FIELD_BYTES);
    if let Some(id) = &mut node.automation_id {
        *id = truncate_utf8(id, MAX_FIELD_BYTES);
    }
    if node.is_password {
        node.value = Some("[REDACTED]".to_string());
    } else if let Some(val) = &mut node.value {
        *val = truncate_utf8(val, MAX_FIELD_BYTES);
    }
    for child in &mut node.children {
        sanitize_node(child);
    }
}

/// Parses a `tree_path` from an element ID like `"el_0_2_1"`.
pub fn format_element_id(path: &[usize]) -> String {
    if path.is_empty() {
        return "el_root".to_string();
    }
    let joined: Vec<String> = path.iter().map(ToString::to_string).collect();
    format!("el_{}", joined.join("_"))
}

/// Collects flattened `CachedElement` entries from a sanitized tree.
pub fn collect_cached_elements(
    hwnd: u64,
    pid: u32,
    process_name: &str,
    root: &UiNode,
) -> Vec<CachedElement> {
    fn walk(
        hwnd: u64,
        pid: u32,
        process_name: &str,
        node: &UiNode,
        path: &[usize],
        out: &mut Vec<CachedElement>,
    ) {
        out.push(CachedElement {
            element_id: node.element_id.clone(),
            hwnd,
            pid,
            process_name: process_name.to_string(),
            tree_path: path.to_vec(),
            bounds: node.bounds,
            control_type: node.control_type.clone(),
            name: node.name.clone(),
            is_password: node.is_password,
            supports_invoke: node.supports_invoke,
        });
        for (idx, child) in node.children.iter().enumerate() {
            let mut next_path = path.to_vec();
            next_path.push(idx);
            walk(hwnd, pid, process_name, child, &next_path, out);
        }
    }

    let mut out = Vec::new();
    walk(hwnd, pid, process_name, root, &[], &mut out);
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn password_field_values_are_unconditionally_redacted() {
        let mut root = UiNode {
            element_id: "el_root".to_string(),
            control_type: "Window".to_string(),
            name: "Sign In".to_string(),
            automation_id: None,
            value: None,
            is_password: false,
            is_enabled: true,
            supports_invoke: false,
            bounds: Rect {
                x: 0,
                y: 0,
                width: 400,
                height: 300,
            },
            children: vec![UiNode {
                element_id: "el_0".to_string(),
                control_type: "Edit".to_string(),
                name: "Password".to_string(),
                automation_id: Some("pwdInput".to_string()),
                value: Some("super-secret-password-123".to_string()),
                is_password: true,
                is_enabled: true,
                supports_invoke: false,
                bounds: Rect {
                    x: 20,
                    y: 40,
                    width: 200,
                    height: 30,
                },
                children: Vec::new(),
            }],
        };

        sanitize_node(&mut root);
        let serialized = serde_json::to_string(&root).unwrap();
        assert!(!serialized.contains("super-secret-password-123"));
        assert_eq!(root.children[0].value.as_deref(), Some("[REDACTED]"));
    }

    #[test]
    fn tree_limits_clamp_to_safe_bounds() {
        assert_eq!(
            TreeLimits::clamped(None, None),
            TreeLimits {
                max_depth: DEFAULT_MAX_DEPTH,
                max_nodes: DEFAULT_MAX_NODES
            }
        );
        assert_eq!(
            TreeLimits::clamped(Some(0), Some(9999)),
            TreeLimits {
                max_depth: 1,
                max_nodes: MAX_ALLOWED_NODES
            }
        );
    }
}

#[cfg(test)]
mod truncation_tests {
    use super::truncate_utf8;

    #[test]
    fn truncated_utf8_includes_ellipsis_in_byte_budget() {
        assert_eq!(truncate_utf8("éééé", 7), "éé...");
        assert_eq!(truncate_utf8("éé", 2), "é");
        assert_eq!(truncate_utf8("éé", 1), "");
    }
}
