//! Pure-Rust linear-time Pike VM regex engine and glob matcher for `fs.search`.

use std::collections::HashSet;

#[derive(Debug, Clone)]
pub enum RegexError {
    Syntax(String),
}

impl std::fmt::Display for RegexError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Syntax(msg) => write!(f, "{msg}"),
        }
    }
}

#[derive(Debug, Clone)]
enum CharMatcher {
    AnyNonNewline,
    Char(char),
    Class {
        negated: bool,
        ranges: Vec<(char, char)>,
        builtins: Vec<BuiltinClass>,
    },
    Builtin(BuiltinClass),
}

#[derive(Debug, Clone, Copy)]
enum BuiltinClass {
    Digit,
    NonDigit,
    Word,
    NonWord,
    Space,
    NonSpace,
}

impl BuiltinClass {
    fn matches(self, c: char) -> bool {
        match self {
            Self::Digit => c.is_ascii_digit(),
            Self::NonDigit => !c.is_ascii_digit(),
            Self::Word => c.is_ascii_alphanumeric() || c == '_',
            Self::NonWord => !(c.is_ascii_alphanumeric() || c == '_'),
            Self::Space => c.is_whitespace(),
            Self::NonSpace => !c.is_whitespace(),
        }
    }
}

impl CharMatcher {
    fn matches(&self, c: char, case_sensitive: bool) -> bool {
        match self {
            Self::AnyNonNewline => c != '\n',
            Self::Char(target) => chars_eq(c, *target, case_sensitive),
            Self::Builtin(b) => b.matches(c),
            Self::Class {
                negated,
                ranges,
                builtins,
            } => {
                let mut matched = builtins.iter().any(|b| b.matches(c));
                if !matched {
                    for &(lo, hi) in ranges {
                        if char_in_range(c, lo, hi, case_sensitive) {
                            matched = true;
                            break;
                        }
                    }
                }
                if *negated { !matched } else { matched }
            }
        }
    }
}

fn chars_eq(a: char, b: char, case_sensitive: bool) -> bool {
    if case_sensitive {
        a == b
    } else {
        a.eq_ignore_ascii_case(&b)
    }
}

fn char_in_range(c: char, lo: char, hi: char, case_sensitive: bool) -> bool {
    if case_sensitive {
        c >= lo && c <= hi
    } else {
        let cl = c.to_ascii_lowercase();
        let ll = lo.to_ascii_lowercase();
        let hl = hi.to_ascii_lowercase();
        (c >= lo && c <= hi) || (cl >= ll && cl <= hl)
    }
}

#[derive(Debug, Clone)]
enum Ast {
    Empty,
    Matcher(CharMatcher),
    StartAnchor,
    EndAnchor,
    WordBoundary {
        negated: bool,
    },
    Concat(Vec<Ast>),
    Alt(Vec<Ast>),
    Repeat {
        inner: Box<Ast>,
        min: usize,
        max: Option<usize>,
        lazy: bool,
    },
}

#[derive(Debug, Clone)]
enum Inst {
    Match,
    Jump(usize),
    Split(usize, usize),
    Consume(CharMatcher),
    AssertStart,
    AssertEnd,
    AssertWordBoundary(bool),
}

#[derive(Debug, Clone)]
pub struct CompiledRegex {
    insts: Vec<Inst>,
    case_sensitive: bool,
}

impl CompiledRegex {
    pub fn compile(pattern: &str, case_sensitive: bool) -> Result<Self, RegexError> {
        let chars: Vec<char> = pattern.chars().collect();
        let mut parser = Parser {
            chars: &chars,
            pos: 0,
            depth: 0,
        };
        let ast = parser.parse_alt()?;
        if parser.pos != parser.chars.len() {
            return Err(RegexError::Syntax(format!(
                "unexpected character '{}' at position {}",
                parser.chars[parser.pos], parser.pos
            )));
        }
        let mut compiler = Compiler { insts: Vec::new() };
        compiler.compile_ast(&ast)?;
        compiler.insts.push(Inst::Match);
        Ok(Self {
            insts: compiler.insts,
            case_sensitive,
        })
    }

    /// Finds the leftmost match on a single line, returning `(byte_start, byte_end)`.
    pub fn find_line(&self, line: &str) -> Option<(usize, usize)> {
        let bytes = line.as_bytes();
        let mut char_positions: Vec<(usize, char)> = line.char_indices().collect();
        char_positions.push((bytes.len(), '\0'));
        let mut seen = vec![usize::MAX; self.insts.len()];

        // Try each starting character position left-to-right (Thompson NFA simulation).
        for start_idx in 0..char_positions.len() {
            if let Some(end_byte) = self.run_from(line, &char_positions, start_idx, &mut seen) {
                return Some((char_positions[start_idx].0, end_byte));
            }
        }
        None
    }

    fn run_from(
        &self,
        line: &str,
        char_positions: &[(usize, char)],
        start_idx: usize,
        seen: &mut [usize],
    ) -> Option<usize> {
        let num_chars = char_positions.len() - 1;
        let mut current: Vec<usize> = Vec::new();
        let mut best_end: Option<usize> = None;
        let base_tag = start_idx.saturating_mul(num_chars.saturating_add(2));

        self.add_epsilon(
            0,
            start_idx,
            line,
            char_positions,
            base_tag,
            seen,
            &mut current,
        );

        for idx in start_idx..=num_chars {
            if current.is_empty() {
                break;
            }
            for &pc in &current {
                if matches!(self.insts[pc], Inst::Match) {
                    best_end = Some(char_positions[idx].0);
                    break;
                }
            }
            if idx == num_chars {
                break;
            }
            let c = char_positions[idx].1;
            let mut next = Vec::new();
            let step_tag = base_tag.saturating_add(idx - start_idx + 1);
            for &pc in &current {
                if let Inst::Consume(ref matcher) = self.insts[pc]
                    && matcher.matches(c, self.case_sensitive)
                {
                    self.add_epsilon(
                        pc + 1,
                        idx + 1,
                        line,
                        char_positions,
                        step_tag,
                        seen,
                        &mut next,
                    );
                }
            }
            current = next;
        }
        best_end
    }

    #[allow(clippy::too_many_arguments)]
    fn add_epsilon(
        &self,
        pc: usize,
        char_idx: usize,
        line: &str,
        char_positions: &[(usize, char)],
        tag: usize,
        seen: &mut [usize],
        out: &mut Vec<usize>,
    ) {
        let mut stack = vec![pc];
        while let Some(cur) = stack.pop() {
            if seen[cur] == tag {
                continue;
            }
            seen[cur] = tag;
            match &self.insts[cur] {
                Inst::Jump(target) => stack.push(*target),
                Inst::Split(a, b) => {
                    // Push b first so a is explored first.
                    stack.push(*b);
                    stack.push(*a);
                }
                Inst::AssertStart => {
                    if char_idx == 0 {
                        stack.push(cur + 1);
                    }
                }
                Inst::AssertEnd => {
                    if char_idx == char_positions.len() - 1 {
                        stack.push(cur + 1);
                    }
                }
                Inst::AssertWordBoundary(negated) => {
                    let is_boundary = is_word_boundary(line, char_positions, char_idx);
                    if is_boundary != *negated {
                        stack.push(cur + 1);
                    }
                }
                Inst::Consume(_) | Inst::Match => out.push(cur),
            }
        }
    }
}

fn is_word_boundary(_line: &str, char_positions: &[(usize, char)], char_idx: usize) -> bool {
    let num_chars = char_positions.len() - 1;
    let prev_word = if char_idx > 0 {
        BuiltinClass::Word.matches(char_positions[char_idx - 1].1)
    } else {
        false
    };
    let next_word = if char_idx < num_chars {
        BuiltinClass::Word.matches(char_positions[char_idx].1)
    } else {
        false
    };
    prev_word != next_word
}

const MAX_GROUP_DEPTH: usize = 64;
const MAX_GLOB_EXPANSIONS: usize = 64;

struct Parser<'a> {
    chars: &'a [char],
    pos: usize,
    depth: usize,
}

impl<'a> Parser<'a> {
    fn peek(&self) -> Option<char> {
        self.chars.get(self.pos).copied()
    }

    fn next(&mut self) -> Option<char> {
        let c = self.peek()?;
        self.pos += 1;
        Some(c)
    }

    fn parse_alt(&mut self) -> Result<Ast, RegexError> {
        let mut branches = vec![self.parse_concat()?];
        while self.peek() == Some('|') {
            self.pos += 1;
            branches.push(self.parse_concat()?);
        }
        if branches.len() == 1 {
            Ok(branches.pop().unwrap_or(Ast::Empty))
        } else {
            Ok(Ast::Alt(branches))
        }
    }

    fn parse_concat(&mut self) -> Result<Ast, RegexError> {
        let mut items = Vec::new();
        while let Some(c) = self.peek() {
            if c == ')' || c == '|' {
                break;
            }
            items.push(self.parse_quantified()?);
        }
        match items.len() {
            0 => Ok(Ast::Empty),
            1 => Ok(items.pop().unwrap_or(Ast::Empty)),
            _ => Ok(Ast::Concat(items)),
        }
    }

    fn parse_quantified(&mut self) -> Result<Ast, RegexError> {
        let atom = self.parse_atom()?;
        let (min, max) = match self.peek() {
            Some('*') => {
                self.pos += 1;
                (0, None)
            }
            Some('+') => {
                self.pos += 1;
                (1, None)
            }
            Some('?') => {
                self.pos += 1;
                (0, Some(1))
            }
            Some('{') => {
                if let Some(bounds) = self.try_parse_brace_quantifier()? {
                    bounds
                } else {
                    return Ok(atom);
                }
            }
            _ => return Ok(atom),
        };
        let lazy = if self.peek() == Some('?') {
            self.pos += 1;
            true
        } else {
            false
        };
        Ok(Ast::Repeat {
            inner: Box::new(atom),
            min,
            max,
            lazy,
        })
    }

    fn try_parse_brace_quantifier(&mut self) -> Result<Option<(usize, Option<usize>)>, RegexError> {
        let saved = self.pos;
        self.pos += 1; // skip '{'
        let Some(min) = self.parse_uint() else {
            self.pos = saved;
            return Ok(None);
        };
        let max = if self.peek() == Some(',') {
            self.pos += 1;
            if self.peek() == Some('}') {
                None
            } else {
                let Some(m) = self.parse_uint() else {
                    self.pos = saved;
                    return Ok(None);
                };
                if m < min {
                    return Err(RegexError::Syntax(format!(
                        "invalid repetition range {{{min},{m}}}"
                    )));
                }
                Some(m)
            }
        } else {
            Some(min)
        };
        if self.next() != Some('}') {
            self.pos = saved;
            return Ok(None);
        }
        if max.unwrap_or(min) > 100 || min > 100 {
            return Err(RegexError::Syntax(
                "repetition bound exceeds limit (100)".to_string(),
            ));
        }
        Ok(Some((min, max)))
    }

    fn parse_uint(&mut self) -> Option<usize> {
        let start = self.pos;
        let mut val = 0usize;
        while let Some(c) = self.peek() {
            if let Some(d) = c.to_digit(10) {
                val = val.saturating_mul(10).saturating_add(d as usize);
                self.pos += 1;
            } else {
                break;
            }
        }
        if self.pos == start { None } else { Some(val) }
    }

    fn parse_atom(&mut self) -> Result<Ast, RegexError> {
        let Some(c) = self.next() else {
            return Err(RegexError::Syntax("unexpected end of regex".to_string()));
        };
        match c {
            '^' => Ok(Ast::StartAnchor),
            '$' => Ok(Ast::EndAnchor),
            '.' => Ok(Ast::Matcher(CharMatcher::AnyNonNewline)),
            '[' => self.parse_class(),
            '(' => {
                if self.depth >= MAX_GROUP_DEPTH {
                    return Err(RegexError::Syntax(format!(
                        "regex group nesting exceeds limit ({MAX_GROUP_DEPTH})"
                    )));
                }
                self.depth += 1;
                // Support optional `(?:...)` non-capturing prefix.
                if self.peek() == Some('?') && self.chars.get(self.pos + 1) == Some(&':') {
                    self.pos += 2;
                }
                let inner = self.parse_alt();
                self.depth -= 1;
                let inner = inner?;
                if self.next() != Some(')') {
                    return Err(RegexError::Syntax("unclosed group '('".to_string()));
                }
                Ok(inner)
            }
            '\\' => self.parse_escape(),
            '*' | '+' | '?' => Err(RegexError::Syntax(format!(
                "quantifier '{c}' has nothing to repeat"
            ))),
            other => Ok(Ast::Matcher(CharMatcher::Char(other))),
        }
    }

    fn parse_escape(&mut self) -> Result<Ast, RegexError> {
        let Some(c) = self.next() else {
            return Err(RegexError::Syntax("trailing backslash".to_string()));
        };
        Ok(match c {
            'd' => Ast::Matcher(CharMatcher::Builtin(BuiltinClass::Digit)),
            'D' => Ast::Matcher(CharMatcher::Builtin(BuiltinClass::NonDigit)),
            'w' => Ast::Matcher(CharMatcher::Builtin(BuiltinClass::Word)),
            'W' => Ast::Matcher(CharMatcher::Builtin(BuiltinClass::NonWord)),
            's' => Ast::Matcher(CharMatcher::Builtin(BuiltinClass::Space)),
            'S' => Ast::Matcher(CharMatcher::Builtin(BuiltinClass::NonSpace)),
            'b' => Ast::WordBoundary { negated: false },
            'B' => Ast::WordBoundary { negated: true },
            'n' => Ast::Matcher(CharMatcher::Char('\n')),
            'r' => Ast::Matcher(CharMatcher::Char('\r')),
            't' => Ast::Matcher(CharMatcher::Char('\t')),
            other => Ast::Matcher(CharMatcher::Char(other)),
        })
    }

    fn parse_class(&mut self) -> Result<Ast, RegexError> {
        let negated = if self.peek() == Some('^') {
            self.pos += 1;
            true
        } else {
            false
        };
        let mut ranges = Vec::new();
        let mut builtins = Vec::new();
        let mut first = true;

        loop {
            let Some(c) = self.next() else {
                return Err(RegexError::Syntax(
                    "unclosed character class '['".to_string(),
                ));
            };
            if c == ']' && !first {
                break;
            }
            first = false;

            if c == '\\' {
                let Some(esc) = self.next() else {
                    return Err(RegexError::Syntax(
                        "trailing backslash in class".to_string(),
                    ));
                };
                match esc {
                    'd' => builtins.push(BuiltinClass::Digit),
                    'D' => builtins.push(BuiltinClass::NonDigit),
                    'w' => builtins.push(BuiltinClass::Word),
                    'W' => builtins.push(BuiltinClass::NonWord),
                    's' => builtins.push(BuiltinClass::Space),
                    'S' => builtins.push(BuiltinClass::NonSpace),
                    'n' => ranges.push(('\n', '\n')),
                    'r' => ranges.push(('\r', '\r')),
                    't' => ranges.push(('\t', '\t')),
                    other => ranges.push((other, other)),
                }
                continue;
            }

            if self.peek() == Some('-') && self.chars.get(self.pos + 1).is_some_and(|&n| n != ']') {
                self.pos += 1; // consume '-'
                let Some(end) = self.next() else {
                    return Err(RegexError::Syntax("unclosed character range".to_string()));
                };
                let end = if end == '\\' {
                    self.next().ok_or_else(|| {
                        RegexError::Syntax("trailing backslash in class range".to_string())
                    })?
                } else {
                    end
                };
                if end < c {
                    return Err(RegexError::Syntax(format!(
                        "character range out of order: '{c}-{end}'"
                    )));
                }
                ranges.push((c, end));
            } else {
                ranges.push((c, c));
            }
        }

        Ok(Ast::Matcher(CharMatcher::Class {
            negated,
            ranges,
            builtins,
        }))
    }
}

struct Compiler {
    insts: Vec<Inst>,
}

impl Compiler {
    fn compile_ast(&mut self, ast: &Ast) -> Result<(), RegexError> {
        match ast {
            Ast::Empty => {}
            Ast::Matcher(m) => self.insts.push(Inst::Consume(m.clone())),
            Ast::StartAnchor => self.insts.push(Inst::AssertStart),
            Ast::EndAnchor => self.insts.push(Inst::AssertEnd),
            Ast::WordBoundary { negated } => {
                self.insts.push(Inst::AssertWordBoundary(*negated));
            }
            Ast::Concat(items) => {
                for item in items {
                    self.compile_ast(item)?;
                }
            }
            Ast::Alt(branches) => {
                let mut jump_placeholders = Vec::new();
                for (i, branch) in branches.iter().enumerate() {
                    if i + 1 < branches.len() {
                        let split_idx = self.insts.len();
                        self.insts.push(Inst::Split(split_idx + 1, 0));
                        self.compile_ast(branch)?;
                        let jmp_idx = self.insts.len();
                        self.insts.push(Inst::Jump(0));
                        jump_placeholders.push(jmp_idx);
                        let next_branch = self.insts.len();
                        self.insts[split_idx] = Inst::Split(split_idx + 1, next_branch);
                    } else {
                        self.compile_ast(branch)?;
                    }
                }
                let end = self.insts.len();
                for jmp_idx in jump_placeholders {
                    self.insts[jmp_idx] = Inst::Jump(end);
                }
            }
            Ast::Repeat {
                inner,
                min,
                max,
                lazy,
            } => {
                for _ in 0..*min {
                    self.compile_ast(inner)?;
                }
                match max {
                    None => {
                        let loop_start = self.insts.len();
                        let split_idx = self.insts.len();
                        self.insts.push(Inst::Split(0, 0));
                        let body_start = self.insts.len();
                        self.compile_ast(inner)?;
                        self.insts.push(Inst::Jump(loop_start));
                        let after = self.insts.len();
                        self.insts[split_idx] = if *lazy {
                            Inst::Split(after, body_start)
                        } else {
                            Inst::Split(body_start, after)
                        };
                    }
                    Some(max_val) => {
                        let optional_count = max_val.saturating_sub(*min);
                        for _ in 0..optional_count {
                            let split_idx = self.insts.len();
                            self.insts.push(Inst::Split(0, 0));
                            let body_start = self.insts.len();
                            self.compile_ast(inner)?;
                            let after = self.insts.len();
                            self.insts[split_idx] = if *lazy {
                                Inst::Split(after, body_start)
                            } else {
                                Inst::Split(body_start, after)
                            };
                        }
                    }
                }
            }
        }
        if self.insts.len() > 8192 {
            return Err(RegexError::Syntax(
                "compiled regex exceeds instruction limit".to_string(),
            ));
        }
        Ok(())
    }
}

/// Matches a glob pattern (with `*`, `**`, `?`, `{a,b}`, `[abc]`) against a workspace-relative path.
/// If `pattern` contains `/`, it matches the full relative path; otherwise it matches the file basename.
pub fn match_glob(pattern: &str, rel_slash_path: &str) -> bool {
    let expanded = expand_braces(pattern);
    for pat in expanded {
        let target = if pat.contains('/') {
            rel_slash_path
        } else {
            rel_slash_path.rsplit('/').next().unwrap_or(rel_slash_path)
        };
        if glob_match_segments(&pat, target) {
            return true;
        }
    }
    false
}

const MAX_GLOB_BRACE_DEPTH: usize = 8;

fn expand_braces(pattern: &str) -> Vec<String> {
    expand_braces_bounded(pattern, 0)
}

fn expand_braces_bounded(pattern: &str, depth: usize) -> Vec<String> {
    if depth >= MAX_GLOB_BRACE_DEPTH {
        return vec![pattern.to_string()];
    }
    let Some(open) = pattern.find('{') else {
        return vec![pattern.to_string()];
    };
    let Some(rel_close) = pattern[open + 1..].find('}') else {
        return vec![pattern.to_string()];
    };
    let close = open + 1 + rel_close;
    let prefix = &pattern[..open];
    let suffix = &pattern[close + 1..];
    let inner = &pattern[open + 1..close];
    let mut out = Vec::new();
    let mut seen = HashSet::new();
    for alt in inner.split(',') {
        for tail in expand_braces_bounded(suffix, depth + 1) {
            if out.len() >= MAX_GLOB_EXPANSIONS {
                return out;
            }
            let candidate = format!("{prefix}{alt}{tail}");
            if seen.insert(candidate.clone()) {
                out.push(candidate);
            }
        }
    }
    out
}

fn glob_match_segments(pat: &str, text: &str) -> bool {
    let mut p_segs: Vec<&str> = Vec::new();
    for seg in pat.split('/') {
        if seg == "**" && p_segs.last().copied() == Some("**") {
            continue;
        }
        p_segs.push(seg);
    }
    let t_segs: Vec<&str> = text.split('/').collect();
    match_seg_slice(&p_segs, &t_segs)
}

fn match_seg_slice(p_segs: &[&str], t_segs: &[&str]) -> bool {
    let (mut pi, mut ti) = (0usize, 0usize);
    let (mut star_pi, mut star_ti) = (None, 0usize);

    while ti < t_segs.len() {
        if pi < p_segs.len() && p_segs[pi] == "**" {
            star_pi = Some(pi);
            star_ti = ti;
            pi += 1;
        } else if pi < p_segs.len()
            && glob_match_single_segment(p_segs[pi].as_bytes(), t_segs[ti].as_bytes())
        {
            pi += 1;
            ti += 1;
        } else if let Some(sp) = star_pi {
            pi = sp + 1;
            star_ti += 1;
            ti = star_ti;
        } else {
            return false;
        }
    }
    while pi < p_segs.len() && p_segs[pi] == "**" {
        pi += 1;
    }
    pi == p_segs.len()
}

fn glob_match_single_segment(pat: &[u8], text: &[u8]) -> bool {
    let (mut pi, mut ti) = (0usize, 0usize);
    let (mut star_pi, mut star_ti) = (None, 0usize);

    while ti < text.len() {
        if pi < pat.len() && (pat[pi] == b'?' || pat[pi] == text[ti]) {
            pi += 1;
            ti += 1;
        } else if pi < pat.len() && pat[pi] == b'*' {
            star_pi = Some(pi);
            star_ti = ti;
            pi += 1;
        } else if let Some(sp) = star_pi {
            pi = sp + 1;
            star_ti += 1;
            ti = star_ti;
        } else {
            return false;
        }
    }
    while pi < pat.len() && pat[pi] == b'*' {
        pi += 1;
    }
    pi == pat.len()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn regex_matches_basic_and_anchored_patterns() {
        let re = CompiledRegex::compile(r"func\s+parse[A-Z]\w+\(", true).unwrap();
        let line = "func parseConfig(raw []byte) error {";
        assert_eq!(re.find_line(line), Some((0, 17)));

        let ci = CompiledRegex::compile("parseconfig", false).unwrap();
        assert_eq!(ci.find_line(line), Some((5, 16)));

        let anchored = CompiledRegex::compile(r"^func\b.*\berror\s*\{$", true).unwrap();
        assert!(anchored.find_line(line).is_some());
    }

    #[test]
    fn glob_matches_filenames_and_double_star() {
        assert!(match_glob("*.go", "go/internal/config/parser.go"));
        assert!(!match_glob("*.rs", "go/internal/config/parser.go"));
        assert!(match_glob("go/**/*.go", "go/internal/config/parser.go"));
        assert!(match_glob("*.{go,rs}", "runner/src/main.rs"));

        // Bounded brace depth and iterative ** matching must not overflow or blow up.
        let deep_braces = "{a,b}".repeat(1000);
        assert!(!match_glob(&deep_braces, "x"));
        assert!(match_glob(
            "**/a/**/a/**/a/**/a/**/a/**/a/x",
            "a/b/a/b/a/b/a/b/a/b/a/x"
        ));
        assert!(!match_glob(
            "**/a/**/a/**/a/**/a/**/a/**/a/x",
            "a/b/a/b/a/b/a/b/a/b/a/y"
        ));
    }
}
