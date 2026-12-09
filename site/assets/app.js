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
      installTabBtns.forEach(function (b) { b.classList.remove("active"); });
      btn.classList.add("active");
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
      { cls: "t-dim", text: "$ vask --provider groq --approval ask" },
      { cls: "t-cyan", text: "[vaskd] attached session sess_01j9x (Landlock ABI 7 · seccomp-bpf · RO .git)" },
      { cls: "t-text", text: "> Trace auth middleware and run Go unit tests" },
      { badge: ["TIER 0 AUTO", "tier-0"], cls: "t-text", text: "parallel(3): fs.search(\"auth\") · fs.read(auth.go) · fs.read(policy.go)  [118ms]" },
      { badge: ["TIER 1 ASK", "tier-1"], cls: "t-cyan", text: "exec.run: CGO_ENABLED=0 go -C go test ./internal/auth/...  [a] allow_once [s] session" },
      { cls: "t-emerald", text: "ok  github.com/vask-ai/vask/internal/auth   0.412s (env_clear · net=deny)" },
      { cls: "t-dim", text: "turn finished · 1.42s total · KV prefix cached · synced to TUI + Web UI" }
    ],
    sync: [
      { cls: "t-dim", text: "$ vask web  # + attached terminal TUI & IDE over vask acp" },
      { cls: "t-emerald", text: "[web] listening http://127.0.0.1:8420 (one-time bearer token issued)" },
      { cls: "t-cyan", text: "[acp] attached editor over UDS -> session.attach(afterSeq=412)" },
      { badge: ["SUBAGENT", "tier-0"], cls: "t-text", text: "spawned isolated worktree worker sub_8a3f -> running race-free diff" },
      { badge: ["CRON", "tier-1"], cls: "t-text", text: "job nightly-verify (@daily) persisted in SQLite WAL -> next run 00:00Z" },
      { cls: "t-dim", text: "SSH disconnected from TUI -> vaskd keeps turn alive -> reconnects cleanly via afterSeq" }
    ],
    wsl: [
      { cls: "t-dim", text: "$ vask win-bridge install --allow-processes notepad.exe,Code.exe" },
      { cls: "t-emerald", text: "[win-bridge] staged %LOCALAPPDATA%\\vask\\vask-win-bridge.exe (stdio pipe, 0 TCP ports)" },
      { badge: ["TIER 1 ASK", "tier-1"], cls: "t-text", text: "mcp__win_bridge__win_list_windows -> Code.exe (pid 18420)" },
      { badge: ["TIER 2 ONCE", "tier-2"], cls: "t-amber", text: "mcp__win_bridge__win_click(button=\"Run\") -> requires allow_once (session grant blocked)" },
      { cls: "t-dim", text: "[guard] IsPassword fields redacted · cmd.exe/powershell.exe/Terminal blocked unconditionally" }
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
        termBtns.forEach(function (b) { b.classList.remove("active"); });
        btn.classList.add("active");
        renderTerminal(btn.getAttribute("data-term-tab"));
      });
    });
  }

  // 4. Live vask.toml Config Generator
  var presetDefaults = {
    groq:       { model: "llama-3.3-70b-versatile", baseUrl: "https://api.groq.com/openai/v1", secret: "GROQ_API_KEY", local: false },
    gemini:     { model: "gemini-2.5-flash", baseUrl: "https://generativelanguage.googleapis.com", secret: "GEMINI_API_KEY", local: false },
    openrouter: { model: "google/gemini-2.5-flash", baseUrl: "https://openrouter.ai/api/v1", secret: "OPENROUTER_API_KEY", local: false },
    openai:     { model: "gpt-4.1-mini", baseUrl: "https://api.openai.com/v1", secret: "OPENAI_API_KEY", local: false },
    deepseek:   { model: "deepseek-chat", baseUrl: "https://api.deepseek.com/v1", secret: "DEEPSEEK_API_KEY", local: false },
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
      'approval_mode = "' + approval + '"         # "ask" | "auto" (Tier 2 always prompts)',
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

  // 5. Docs search filter & scroll-spy
  var searchInput = document.getElementById("docs-search");
  var docSections = document.querySelectorAll(".doc-section");
  var emptySearch = document.getElementById("docs-empty-search");
  var navLinks = document.querySelectorAll(".docs-nav a");

  if (searchInput && docSections.length) {
    document.addEventListener("keydown", function (ev) {
      if (ev.key === "/" && document.activeElement !== searchInput && !/INPUT|TEXTAREA|SELECT/.test(document.activeElement.tagName)) {
        ev.preventDefault();
        searchInput.focus();
      }
    });

    searchInput.addEventListener("input", function () {
      var q = searchInput.value.trim().toLowerCase();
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
