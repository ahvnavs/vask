/* vask — lightweight vanilla JS interactions (zero dependencies) */

(function () {
  "use strict";

  // 1. Generic copy-to-clipboard buttons
  document.addEventListener("click", function (ev) {
    var btn = ev.target.closest("[data-copy-target], [data-copy-text]");
    if (!btn) return;

    var text = "";
    if (btn.hasAttribute("data-copy-text")) {
      text = btn.getAttribute("data-copy-text") || "";
    } else {
      var targetId = btn.getAttribute("data-copy-target");
      var el = targetId ? document.getElementById(targetId) : null;
      if (el) text = el.textContent || "";
    }

    if (!text) return;
    navigator.clipboard.writeText(text.trim()).then(function () {
      var orig = btn.textContent;
      btn.textContent = "Copied";
      btn.classList.add("copied");
      window.setTimeout(function () {
        btn.textContent = orig;
        btn.classList.remove("copied");
      }, 1500);
    }).catch(function () {});
  });

  function selectToggle(buttons, selected) {
    buttons.forEach(function (button) {
      var active = button === selected;
      button.classList.toggle("active", active);
      button.setAttribute("aria-pressed", String(active));
    });
  }

  var menu = document.querySelector(".nav-toggle");
  if (menu) {
    var nav = document.getElementById("primary-nav");
    var mobileNav = window.matchMedia("(width < 768px)");
    var setMenu = function (open) {
      menu.setAttribute("aria-expanded", String(open));
      nav.classList.toggle("nav-open", open);
    };
    menu.closest("header").classList.add("has-nav-toggle");
    menu.addEventListener("click", function () {
      setMenu(menu.getAttribute("aria-expanded") !== "true");
    });
    nav.addEventListener("click", function (event) {
      if (event.target.closest("a") && mobileNav.matches) setMenu(false);
    });
    menu.closest("header").addEventListener("keydown", function (event) {
      if (event.key === "Escape" && menu.getAttribute("aria-expanded") === "true") {
        setMenu(false);
        menu.focus();
      }
    });
    mobileNav.addEventListener("change", function () { setMenu(false); });
  }

  // 2. Install bar tabs on index.html
  var installCommands = {
    curl: "curl -fsSL https://ahvnavs.github.io/vask/install.sh | sh",
    source: "git clone https://github.com/ahvnavs/vask.git && cd vask && make verify && make install",
    wsl: "make build-win-bridge && vask win-bridge install --allow-processes notepad.exe,Code.exe"
  };

  var installText = document.getElementById("install-cmd-text");
  var installCopy = document.getElementById("install-copy-btn");
  var installTabBtns = document.querySelectorAll("[data-install-tab]");
  installTabBtns.forEach(function (btn) {
    btn.addEventListener("click", function () {
      var key = btn.getAttribute("data-install-tab");
      selectToggle(installTabBtns, btn);
      if (installText && installCommands[key]) {
        installText.textContent = installCommands[key];
      }
      if (installCopy && installCommands[key]) {
        installCopy.setAttribute("data-copy-text", installCommands[key]);
      }
    });
  });

  // 3. Interactive Hero Terminal scenarios
  var scenarios = {
    sandbox: [
      { cls: "t-dim", text: "$ vask" },
      { cls: "t-emerald", text: "[bootstrap] detected GROQ_API_KEY -> groq/llama-3.3-70b-versatile + 5 starter commands" },
      { cls: "t-emerald", text: "[vaskd] Landlock ABI 7 · seccomp-bpf · RO .git · tool_scope=core_tools_first" },
      { cls: "t-text", text: "[Pasted #1 · 18 lines · 740 B] Fix race in session actor and verify tests" },
      { badge: ["READ-ONLY", "tier-0"], cls: "t-text", text: "parallel(2): fs_search(\"sessionActor\") · fs_read(session.go)" },
      { badge: ["WORKSPACE EDIT", "tier-1"], cls: "t-bronze", text: "fs_patch(session.go) · exec_run: go test ./internal/daemon/..." },
      { cls: "t-emerald", text: "ok  github.com/vask-ai/vask/internal/daemon   0.48s" }
    ],
    sync: [
      { cls: "t-dim", text: "$ vask web  # + attached terminal TUI & editor over vask acp" },
      { cls: "t-emerald", text: "[web] listening http://127.0.0.1:8420 (one-time bearer token issued)" },
      { cls: "t-bronze", text: "[acp] attached editor over UDS -> session.attach(afterSeq=412)" },
      { badge: ["SUBAGENT", "tier-0"], cls: "t-text", text: "spawned isolated worktree worker sub_8a3f -> running race-free diff" },
      { badge: ["CRON", "tier-1"], cls: "t-text", text: "job nightly-verify (@daily) persisted in SQLite WAL -> next run 00:00Z" },
      { cls: "t-dim", text: "SSH disconnected -> vaskd keeps turn alive -> reconnects via vask attach" }
    ],
    wsl: [
      { cls: "t-dim", text: "$ vask win-bridge install --allow-processes notepad.exe,Code.exe" },
      { cls: "t-emerald", text: "[win-bridge] staged %LOCALAPPDATA%\\vask\\vask-win-bridge.exe (stdio pipe, 0 TCP ports)" },
      { badge: ["WORKSPACE EDIT", "tier-1"], cls: "t-text", text: "mcp__win_bridge__win_list_windows -> Code.exe (pid 18420)" },
      { badge: ["ELEVATED ACTION", "tier-2"], cls: "t-danger", text: "mcp__win_bridge__win_click(button=\"Run\") -> requires allow_once" },
      { cls: "t-dim", text: "[guard] IsPassword fields redacted · cmd.exe/powershell.exe/Terminal blocked" }
    ]
  };

  var terminalBody = document.getElementById("hero-terminal-body");
  var termBtns = document.querySelectorAll("[data-term-tab]");
  function renderTerminal(key) {
    if (!terminalBody || !scenarios[key]) return;
    terminalBody.innerHTML = "";
    scenarios[key].forEach(function (line, idx) {
      var row = document.createElement("div");
      row.className = "t-line";
      row.style.animationDelay = (idx * 65) + "ms";
      if (line.badge) {
        var b = document.createElement("span");
        b.className = "tier-badge " + line.badge[1];
        b.textContent = line.badge[0];
        row.appendChild(b);
      }
      var span = document.createElement("span");
      span.className = line.cls || "t-text";
      span.textContent = line.text;
      row.appendChild(span);
      terminalBody.appendChild(row);
    });
  }

  if (terminalBody) {
    renderTerminal("sandbox");
    termBtns.forEach(function (btn) {
      btn.addEventListener("click", function () {
        selectToggle(termBtns, btn);
        renderTerminal(btn.getAttribute("data-term-tab"));
      });
    });
  }

  // 4. "Paste & Watch Vask Work" interactive workflow switcher
  var workflowScenarios = {
    fix: {
      meta: "Mode: code · Safety: Read-Only + Workspace Edit",
      prompt: "Pasted multi-line bug report (14 lines):\n\nUsers hit a panic when `ParseConfig` receives an empty\nTOML table in @go/internal/config/config.go.\n\n1. Inspect `ParseConfig` and add a guard for nil maps\n2. Add a regression unit test\n3. Run `go test ./internal/config/...` and summarize",
      steps: [
        {
          badge: ["READ-ONLY", "tier-0"],
          title: "parallel(2): fs_search(\"ParseConfig\") · fs_read(config.go)",
          detail: "Located ParseConfig at line 118; inspected test coverage in config_test.go (94ms)."
        },
        {
          badge: ["WORKSPACE EDIT", "tier-1"],
          title: "fs_patch(go/internal/config/config.go, config_test.go)",
          diff: [
            { cls: "wf-diff-meta", text: "@@ -122,4 +122,7 @@" },
            { cls: "wf-diff-del", text: "- cfg.Profiles[name] = prof" },
            { cls: "wf-diff-add", text: "+ if cfg.Profiles == nil { cfg.Profiles = map[string]ProfileConfig{} }" },
            { cls: "wf-diff-add", text: "+ cfg.Profiles[name] = prof" }
          ]
        },
        {
          badge: ["WORKSPACE EDIT", "tier-1"],
          title: "exec_run: CGO_ENABLED=0 go -C go test ./internal/config/...",
          detail: "ok  github.com/vask-ai/vask/internal/config  0.31s (env_clear · net=deny · .git=RO)"
        },
        {
          badge: ["SUMMARY", "tier-0"],
          title: "Verified fix across 2 files · 1.48s total",
          detail: "Initialized nil Profiles map before write and added TestParseEmptyTable."
        }
      ]
    },
    plan: {
      meta: "Mode: architect (read-only) · Safety: Read-Only Only",
      prompt: "/mode architect\n\nAnalyze @go/internal/daemon/ and @go/internal/store/ to design\na zero-downtime SQLite schema migration for session tags.\nDo not edit files yet—return a concrete rollout plan.",
      steps: [
        {
          badge: ["READ-ONLY", "tier-0"],
          title: "Mode lock active: fs_patch and exec_run disabled",
          detail: "vaskd exposes only fs_list, fs_read, fs_search, and fs_rag_search."
        },
        {
          badge: ["READ-ONLY", "tier-0"],
          title: "fs_rag_search(\"schema_migrations\") · fs_list(go/internal/store/migrations)",
          detail: "Inspected 0001..0004 embedded migrations and single-writer actor boundaries."
        },
        {
          badge: ["SUMMARY", "tier-0"],
          title: "Architecture plan delivered with exact file & migration targets",
          detail: "Proposed additive 0005_session_tags.sql, store projection helpers, and IPC fields."
        }
      ]
    },
    pipe: {
      meta: "Headless Pipe · Output: text · Quiet: enabled",
      prompt: "$ git diff HEAD~1 | vask -p \"Write a concise conventional commit message\" --output-format text --quiet\n\n$ kubectl logs deploy/api --tail=120 | vask -p \"Identify root cause\" --mode plan",
      steps: [
        {
          badge: ["PIPE STDIN", "tier-0"],
          title: "Bounded UTF-8 stdin ingested safely into <stdin> block",
          detail: "Mentions inside piped logs never trigger false workspace file lookups."
        },
        {
          badge: ["READ-ONLY", "tier-0"],
          title: "Single-turn inference via HTTP/2 keep-alive transport",
          detail: "fix(daemon): prevent nil map panic in session config merge"
        },
        {
          badge: ["SUMMARY", "tier-0"],
          title: "Clean stdout output ready for scripts and CI pipelines",
          detail: "Supports text, json, and streaming ndjson formats."
        }
      ]
    },
    win: {
      meta: "WSL2 Stdio Bridge · Safety: Tier 1 + Tier 2 Gated",
      prompt: "Inspect the open Notepad window on Windows, summarize its\nvisible status bar text, and focus it only if confirmation is approved.",
      steps: [
        {
          badge: ["WORKSPACE EDIT", "tier-1"],
          title: "mcp__win_bridge__win_list_windows · win_inspect_tree",
          detail: "Found notepad.exe (pid 14220). Password fields automatically emit [REDACTED]."
        },
        {
          badge: ["ELEVATED ACTION", "tier-2"],
          title: "mcp__win_bridge__win_focus_window -> awaiting allow_once",
          detail: "Session grant disabled on Tier 2 GUI focus/click/type actions."
        },
        {
          badge: ["GUARD", "tier-0"],
          title: "Hardcoded host-escape blocklist enforced inside vask-win-bridge.exe",
          detail: "Terminals, cmd.exe, powershell.exe, elevation prompts, and password managers blocked."
        }
      ]
    }
  };

  var wfPromptEl = document.getElementById("wf-prompt");
  var wfStepsEl = document.getElementById("wf-steps");
  var wfMetaBadge = document.getElementById("wf-meta-badge");
  var wfTabBtns = document.querySelectorAll("[data-wf-tab]");

  function renderWorkflow(key) {
    var sc = workflowScenarios[key];
    if (!sc || !wfPromptEl || !wfStepsEl) return;
    if (wfMetaBadge) wfMetaBadge.textContent = sc.meta;
    wfPromptEl.textContent = sc.prompt;
    wfStepsEl.innerHTML = "";
    sc.steps.forEach(function (st, idx) {
      var box = document.createElement("div");
      box.className = "wf-step";
      box.style.animationDelay = (idx * 75) + "ms";

      var head = document.createElement("div");
      head.className = "wf-step-head";
      var badge = document.createElement("span");
      badge.className = "tier-badge " + st.badge[1];
      badge.textContent = st.badge[0];
      var title = document.createElement("strong");
      title.textContent = st.title;
      head.appendChild(badge);
      head.appendChild(title);
      box.appendChild(head);

      if (st.detail) {
        var detail = document.createElement("div");
        detail.className = "t-dim";
        detail.textContent = st.detail;
        box.appendChild(detail);
      }

      if (Array.isArray(st.diff)) {
        var diffBox = document.createElement("div");
        diffBox.className = "wf-diff";
        st.diff.forEach(function (dl) {
          var row = document.createElement("div");
          row.className = dl.cls || "";
          row.textContent = dl.text;
          diffBox.appendChild(row);
        });
        box.appendChild(diffBox);
      }
      wfStepsEl.appendChild(box);
    });
  }

  if (wfPromptEl && wfStepsEl) {
    renderWorkflow("fix");
    wfTabBtns.forEach(function (btn) {
      btn.addEventListener("click", function () {
        selectToggle(wfTabBtns, btn);
        renderWorkflow(btn.getAttribute("data-wf-tab"));
      });
    });
  }

  // 5. Live vask.toml Config Generator
  var presetDefaults = {
    groq:       { model: "llama-3.3-70b-versatile", baseUrl: "https://api.groq.com/openai/v1", secret: "GROQ_API_KEY", local: false },
    anthropic:  { model: "claude-sonnet-5-5", baseUrl: "https://api.anthropic.com", secret: "ANTHROPIC_API_KEY", local: false },
    gemini:     { model: "gemini-3.5-flash-lite", baseUrl: "https://generativelanguage.googleapis.com", secret: "GEMINI_API_KEY", local: false },
    openrouter: { model: "google/gemini-3.5-flash-lite", baseUrl: "https://openrouter.ai/api/v1", secret: "OPENROUTER_API_KEY", local: false },
    openai:     { model: "gpt-4.1-mini", baseUrl: "https://api.openai.com/v1", secret: "OPENAI_API_KEY", local: false },
    deepseek:   { model: "deepseek-chat", baseUrl: "https://api.deepseek.com/v1", secret: "DEEPSEEK_API_KEY", local: false },
    mistral: { model: "mistral-large-latest", baseUrl: "https://api.mistral.ai/v1", secret: "MISTRAL_API_KEY", local: false },
    together: { model: "meta-llama/Llama-3.3-70B-Instruct-Turbo", baseUrl: "https://api.together.xyz/v1", secret: "TOGETHER_API_KEY", local: false },
    fireworks: { model: "accounts/fireworks/models/llama-v3p3-70b-instruct", baseUrl: "https://api.fireworks.ai/inference/v1", secret: "FIREWORKS_API_KEY", local: false },
    ollama:     { model: "qwen2.5-coder:32b", baseUrl: "http://127.0.0.1:11434", secret: "", local: true },
    lmstudio:   { model: "default", baseUrl: "http://127.0.0.1:1234/v1", secret: "", local: true },
    vllm:       { model: "default", baseUrl: "http://127.0.0.1:8000/v1", secret: "", local: true },
    llamacpp:   { model: "default", baseUrl: "http://127.0.0.1:8080/v1", secret: "", local: true }
  };

  var genProvider = document.getElementById("gen-provider");
  var genModel = document.getElementById("gen-model");
  var genApproval = document.getElementById("gen-approval");
  var genToolScope = document.getElementById("gen-tool-scope");
  var genLazyMcp = document.getElementById("gen-expose-mcp");
  var genWebUi = document.getElementById("gen-web-ui");
  var genTomlOut = document.getElementById("gen-toml-out");
  var genCliOut = document.getElementById("gen-cli-out");

  function updateGenerator(resetModel) {
    if (!genProvider || !genTomlOut || !genCliOut) return;
    var p = genProvider.value;
    var info = presetDefaults[p] || presetDefaults.groq;
    if (resetModel && genModel) {
      genModel.value = info.model;
    }
    var modelVal = (genModel && genModel.value.trim()) ? genModel.value.trim() : info.model;
    var approval = genApproval ? genApproval.value : "ask";
    var toolScope = genToolScope ? genToolScope.value : "core_tools_first";
    var exposeMcp = genLazyMcp ? genLazyMcp.value : "auto";
    var enableWeb = genWebUi ? genWebUi.checked : false;

    var lines = [
      "# ~/.config/vask/vask.toml",
      'provider = "' + p + '"',
      'model = "' + modelVal + '"',
      'approval_mode = "' + approval + '"         # "ask" | "auto" (Elevated actions always prompt)',
      'tool_scope = "' + toolScope + '"',
      'expose_mcp_tools = "' + exposeMcp + '"',
      "auto_compact_tokens = 24000",
      "agents_md_max_bytes = 32768"
    ];
    if (p === "ollama") {
      lines.push('ollama_base_url = "' + info.baseUrl + '"');
    }
    if (enableWeb) {
      lines.push('web_addr = "127.0.0.1:8420"');
    }

    lines.push("");
    lines.push("[profiles.local-only]");
    lines.push('provider = "openai_compat"');
    lines.push('model = "qwen2.5-coder:32b"');
    lines.push("local_only = true");

    genTomlOut.textContent = lines.join("\n");

    var cliLines = [];
    if (info.secret) {
      cliLines.push("# 1. Store key in XChaCha20-Poly1305 vault (interactive or stdin)");
      cliLines.push("vask init --provider " + p + " --model " + modelVal + " --approval " + approval);
      cliLines.push("# Or update vault secret directly: vask auth set " + p);
    } else {
      cliLines.push("# 1. Initialize local inference endpoint (" + info.baseUrl + ")");
      cliLines.push("vask init --provider " + p + " --model " + modelVal + " --base-url " + info.baseUrl + " --approval " + approval);
    }
    cliLines.push("# 2. Verify sandbox + benchmark round-trip latency");
    cliLines.push("vask doctor && vask bench --provider " + p + " --model " + modelVal);
    genCliOut.textContent = cliLines.join("\n");
  }

  if (genProvider) {
    updateGenerator(true);
    genProvider.addEventListener("change", function () { updateGenerator(true); });
    [genModel, genApproval, genToolScope, genLazyMcp, genWebUi].forEach(function (el) {
      if (el) el.addEventListener("input", function () { updateGenerator(false); });
      if (el) el.addEventListener("change", function () { updateGenerator(false); });
    });
  }

  // 6. Docs search filter, capability chips, mobile drawer & scroll-spy
  var searchInput = document.getElementById("docs-search");
  var docSections = document.querySelectorAll(".doc-section");
  var emptySearch = document.getElementById("docs-empty-search");
  var navLinks = document.querySelectorAll(".docs-nav a");
  var capChips = document.querySelectorAll("[data-doc-filter]");
  var mobileToggle = document.getElementById("docs-mobile-toggle");
  var docsNavList = document.getElementById("docs-nav-list");

  function applyDocsFilter(query) {
    if (!docSections.length) return;
    var q = (query || "").trim().toLowerCase();
    var matches = 0;
    docSections.forEach(function (sec) {
      var text = (sec.textContent || "").toLowerCase();
      var show = !q || text.indexOf(q) !== -1;
      sec.style.display = show ? "" : "none";
      if (show) matches++;
    });
    if (emptySearch) {
      emptySearch.style.display = matches === 0 ? "block" : "none";
    }
  }

  if (searchInput && docSections.length) {
    document.addEventListener("keydown", function (ev) {
      if (ev.key === "/" && document.activeElement !== searchInput && !/INPUT|TEXTAREA|SELECT/.test(document.activeElement.tagName)) {
        ev.preventDefault();
        searchInput.focus();
      }
    });

    searchInput.addEventListener("input", function () {
      applyDocsFilter(searchInput.value);
    });

    capChips.forEach(function (chip) {
      chip.addEventListener("click", function () {
        var val = chip.getAttribute("data-doc-filter") || "";
        searchInput.value = val;
        applyDocsFilter(val);
      });
    });
  }

  if (mobileToggle && docsNavList) {
    mobileToggle.addEventListener("click", function () {
      var collapsed = docsNavList.classList.toggle("mobile-collapsed");
      mobileToggle.setAttribute("aria-expanded", collapsed ? "false" : "true");
    });
    navLinks.forEach(function (a) {
      a.addEventListener("click", function () {
        docsNavList.classList.add("mobile-collapsed");
        mobileToggle.setAttribute("aria-expanded", "false");
      });
    });
  }

  if (docSections.length && navLinks.length && "IntersectionObserver" in window) {
    var linkMap = {};
    navLinks.forEach(function (a) {
      var href = a.getAttribute("href");
      if (href && href.charAt(0) === "#") linkMap[href.slice(1)] = a;
    });

    var observer = new IntersectionObserver(function (entries) {
      entries.forEach(function (entry) {
        if (entry.isIntersecting && linkMap[entry.target.id]) {
          navLinks.forEach(function (l) { l.classList.remove("active"); });
          linkMap[entry.target.id].classList.add("active");
        }
      });
    }, { rootMargin: "-15% 0px -70% 0px", threshold: 0.01 });

    docSections.forEach(function (sec) { observer.observe(sec); });
  }
})();
