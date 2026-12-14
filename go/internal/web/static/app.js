(() => {
  const state = {
    authenticated: false,
    status: null,
    sessions: [],
    activeSessionId: "",
    activeSession: null,
    lastSeq: 0,
    ws: null,
    wsReconnectTimer: null,
    wsReconnectAttempts: 0,
    sessionGeneration: 0,
    transcriptFrame: null,
    showReasoning: false,
    pendingApprovals: [],
    entries: [],
    toolsByCallId: new Map(),
    turnUsage: new Map(),
    activeAsst: null,
    activeReason: null,
    drawerMode: "",
  };

  const el = {
    authGate: document.getElementById("auth-gate"),
    appShell: document.getElementById("app-shell"),
    loginForm: document.getElementById("login-form"),
    tokenInput: document.getElementById("token-input"),
    loginError: document.getElementById("login-error"),
    daemonVersion: document.getElementById("daemon-version"),
    refreshSessionsBtn: document.getElementById("refresh-sessions-btn"),
    newSessionForm: document.getElementById("new-session-form"),
    newWsInput: document.getElementById("new-ws-input"),
    newTitleInput: document.getElementById("new-title-input"),
    newProfileSelect: document.getElementById("new-profile-select"),
    newApprovalSelect: document.getElementById("new-approval-select"),
    newModelInput: document.getElementById("new-model-input"),
    sessionsList: document.getElementById("sessions-list"),
    activeSessionBadge: document.getElementById("active-session-badge"),
    activeWsBadge: document.getElementById("active-ws-badge"),
    activeModelBadge: document.getElementById("active-model-badge"),
    sandboxBadge: document.getElementById("sandbox-badge"),
    agentsBadge: document.getElementById("agents-badge"),
    wsStatusBadge: document.getElementById("ws-status-badge"),
    toggleReasoningBtn: document.getElementById("toggle-reasoning-btn"),
    diffDrawerBtn: document.getElementById("diff-drawer-btn"),
    agentsDrawerBtn: document.getElementById("agents-drawer-btn"),
    modelsDrawerBtn: document.getElementById("models-drawer-btn"),
    logoutBtn: document.getElementById("logout-btn"),
    transcript: document.getElementById("transcript"),
    approvalBanner: document.getElementById("approval-banner"),
    approvalTierBadge: document.getElementById("approval-tier-badge"),
    approvalTool: document.getElementById("approval-tool"),
    approvalSummary: document.getElementById("approval-summary"),
    approvalDetails: document.getElementById("approval-details"),
    approveOnceBtn: document.getElementById("approve-once-btn"),
    approveSessionBtn: document.getElementById("approve-session-btn"),
    denyBtn: document.getElementById("deny-btn"),
    tier2Note: document.getElementById("tier2-note"),
    composerForm: document.getElementById("composer-form"),
    promptInput: document.getElementById("prompt-input"),
    modeSelect: document.getElementById("mode-select"),
    cancelTurnBtn: document.getElementById("cancel-turn-btn"),
    sendTurnBtn: document.getElementById("send-turn-btn"),
    sideDrawer: document.getElementById("side-drawer"),
    drawerTitle: document.getElementById("drawer-title"),
    drawerBody: document.getElementById("drawer-body"),
    drawerRefreshBtn: document.getElementById("drawer-refresh-btn"),
    drawerCloseBtn: document.getElementById("drawer-close-btn"),
  };

  const sidebar = document.querySelector("#app-shell > #sessions-sidebar");
  const sidebarToggle = document.getElementById("sessions-toggle");
  const sidebarClose = document.getElementById("sessions-close");
  const sidebarBackdrop = document.getElementById("sessions-backdrop");
  const narrowScreen = window.matchMedia("(width < 900px)");

  function setSessionsOpen(open, restoreFocus = false) {
    if (!sidebar) return;
    const mobile = narrowScreen.matches;
    open = mobile && open;
    el.appShell.classList.toggle("sessions-open", open);
    sidebar.inert = mobile && !open;
    el.appShell.querySelector(".main-pane").inert = open;
    el.sideDrawer.inert = open;
    sidebarToggle.setAttribute("aria-expanded", String(open));
    if (open) sidebarClose.focus();
    else if (restoreFocus && mobile) sidebarToggle.focus();
  }

  if (sidebar) {
    sidebarToggle.addEventListener("click", () => setSessionsOpen(true));
    sidebarClose.addEventListener("click", () => setSessionsOpen(false, true));
    sidebarBackdrop.addEventListener("click", () => setSessionsOpen(false, true));
    sidebar.addEventListener("keydown", (event) => {
      if (event.key === "Escape" && narrowScreen.matches) setSessionsOpen(false, true);
    });
    narrowScreen.addEventListener("change", () => {
      const hadSidebarFocus = sidebar.contains(document.activeElement);
      setSessionsOpen(false, hadSidebarFocus);
      if (!narrowScreen.matches && hadSidebarFocus) el.refreshSessionsBtn.focus();
    });
    setSessionsOpen(false);
  }

  async function apiFetch(path, opts = {}) {
    const res = await fetch(path, {
      credentials: "same-origin",
      headers: {
        "Content-Type": "application/json",
        ...(opts.headers || {}),
      },
      ...opts,
    });
    if (res.status === 401) {
      showAuthGate("Authentication required.");
      throw new Error("unauthorized");
    }
    const data = await res.json().catch(() => ({}));
    if (!res.ok) {
      const msg = data && data.error && data.error.message ? data.error.message : res.statusText;
      throw new Error(msg || "request failed");
    }
    return data;
  }

  function showAuthGate(errText) {
    setSessionsOpen(false);
    state.authenticated = false;
    state.activeSessionId = "";
    state.activeSession = null;
    state.sessionGeneration++;
    state.wsReconnectAttempts = 0;
    closeWebSocket();
    resetTranscriptState();
    updateTopbarSessionMeta();
    el.appShell.classList.add("hidden");
    el.authGate.classList.remove("hidden");
    if (errText) {
      el.loginError.textContent = errText;
      el.loginError.classList.remove("hidden");
    } else {
      el.loginError.classList.add("hidden");
    }
  }

  function showAppShell() {
    state.authenticated = true;
    el.authGate.classList.add("hidden");
    el.appShell.classList.remove("hidden");
  }

  function closeWebSocket() {
    if (state.wsReconnectTimer) {
      clearTimeout(state.wsReconnectTimer);
      state.wsReconnectTimer = null;
    }
    if (state.ws) {
      try { state.ws.close(); } catch (_) {}
      state.ws = null;
    }
    el.wsStatusBadge.textContent = "disconnected";
    el.wsStatusBadge.className = "badge badge-muted";
  }

  async function bootstrap() {
    const params = new URLSearchParams(window.location.search);
    const authErr = params.get("auth_error");
    if (authErr) {
      window.history.replaceState(null, "", "/");
    }
    try {
      await apiFetch("/api/auth/session", { method: "GET" });
      showAppShell();
      await loadInitialData();
    } catch (_) {
      showAuthGate(authErr ? "Login code was invalid or expired." : "");
    }
  }

  async function loadInitialData() {
    const [status, sessionsRes, modelsRes] = await Promise.all([
      apiFetch("/api/status", { method: "GET" }),
      apiFetch("/api/sessions?limit=100", { method: "GET" }),
      apiFetch("/api/models", { method: "GET" }).catch(() => null),
    ]);
    state.status = status;
    el.daemonVersion.textContent = status.daemonVersion ? "v" + status.daemonVersion : "vaskd";
    if (status.defaultWorkspace && !el.newWsInput.value) {
      el.newWsInput.value = status.defaultWorkspace;
    }
    if (!status.runnerReady) {
      el.sandboxBadge.textContent = "runner:missing";
      el.sandboxBadge.className = "badge badge-warn";
    } else {
      el.sandboxBadge.textContent = status.landlockAbi > 0 ? "LANDLOCK" : "Runner ready";
      el.sandboxBadge.className = "badge badge-ok";
    }

    if (modelsRes && Array.isArray(modelsRes.profiles)) {
      el.newProfileSelect.textContent = "";
      const defOpt = document.createElement("option");
      defOpt.value = "";
      defOpt.textContent = "default (" + (modelsRes.defaultProfile || "coding") + ")";
      el.newProfileSelect.appendChild(defOpt);
      for (const p of modelsRes.profiles) {
        const opt = document.createElement("option");
        opt.value = p.name;
        opt.textContent = p.name + " (" + p.model + ")";
        el.newProfileSelect.appendChild(opt);
      }
    }

    state.sessions = sessionsRes.sessions || [];
    renderSessionsList();

    if (!state.activeSessionId && state.sessions.length > 0) {
      selectSession(state.sessions[0].sessionId);
    }
    refreshAgentsBadge().catch(() => {});
  }

  async function refreshSessions() {
    const res = await apiFetch("/api/sessions?limit=100", { method: "GET" });
    state.sessions = res.sessions || [];
    renderSessionsList();
  }

  function renderSessionsList() {
    el.sessionsList.textContent = "";
    if (state.sessions.length === 0) {
      const empty = document.createElement("div");
      empty.className = "muted";
      empty.textContent = "Choose a workspace to start your first session.";
      el.sessionsList.appendChild(empty);
      return;
    }
    for (const s of state.sessions) {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "session-item" + (s.sessionId === state.activeSessionId ? " active" : "");
      btn.addEventListener("click", () => selectSession(s.sessionId));

      const top = document.createElement("div");
      top.className = "session-item-top";

      const title = document.createElement("span");
      title.className = "session-title";
      title.textContent = s.title || s.sessionId;

      const statusBadge = document.createElement("span");
      statusBadge.className = statusBadgeClass(s.status);
      statusBadge.textContent = s.status;

      top.appendChild(title);
      top.appendChild(statusBadge);

      const meta = document.createElement("div");
      meta.className = "session-meta";
      meta.textContent = s.workspaceRoot + " · #" + s.lastSeq;

      btn.appendChild(top);
      btn.appendChild(meta);
      el.sessionsList.appendChild(btn);
    }
  }

  function statusBadgeClass(status) {
    switch (status) {
      case "running":
        return "badge badge-warn";
      case "awaiting_approval":
        return "badge badge-danger";
      case "failed":
        return "badge badge-danger";
      default:
        return "badge badge-muted";
    }
  }

  function resetTranscriptState() {
    state.lastSeq = 0;
    state.pendingApprovals = [];
    state.entries = [];
    state.toolsByCallId.clear();
    state.turnUsage.clear();
    state.activeAsst = null;
    state.activeReason = null;
    renderTranscript();
    renderApprovalBanner();
  }

  function selectSession(sessionId) {
    if (!sessionId) return;
    setSessionsOpen(false, el.appShell.classList.contains("sessions-open"));
    state.activeSessionId = sessionId;
    state.activeSession = null;
    state.sessionGeneration++;
    state.wsReconnectAttempts = 0;
    resetTranscriptState();
    updateTopbarSessionMeta();
    renderSessionsList();
    connectWebSocket(sessionId, 0);
    if (state.drawerMode === "diff") {
      loadDiffDrawer();
    } else if (state.drawerMode === "agents") {
      loadAgentsAndSchedulesDrawer();
    }
    refreshAgentsBadge().catch(() => {});
  }

  function connectWebSocket(sessionId, afterSeq) {
    closeWebSocket();
    const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
    const wsURL = `${proto}//${window.location.host}/ws?sessionId=${encodeURIComponent(sessionId)}&afterSeq=${afterSeq}`;
    el.wsStatusBadge.textContent = "connecting";
    el.wsStatusBadge.className = "badge badge-warn";

    const generation = state.sessionGeneration;
    const isCurrent = () => state.authenticated &&
      state.activeSessionId === sessionId && state.sessionGeneration === generation;
    const ws = new WebSocket(wsURL);
    state.ws = ws;

    ws.onopen = () => {
      if (state.ws !== ws) return;
      el.wsStatusBadge.textContent = "live";
      el.wsStatusBadge.className = "badge badge-ok";
    };

    ws.onmessage = (msg) => {
      if (state.ws !== ws) return;
      let frame;
      try {
        frame = JSON.parse(msg.data);
      } catch (_) {
        return;
      }
      if (frame.type === "session.snapshot" && frame.session) {
        state.wsReconnectAttempts = 0;
        state.activeSession = frame.session;
        state.pendingApprovals = Array.isArray(frame.pendingApprovals) ? frame.pendingApprovals : [];
        if (el.modeSelect && frame.session.mode) {
          el.modeSelect.value = frame.session.mode;
        }
        updateTopbarSessionMeta();
        renderApprovalBanner();
      } else if (frame.type === "event.emitted" && frame.event) {
        applyEvent(frame.event);
      }
    };

    ws.onclose = () => {
      if (state.ws !== ws) return;
      state.ws = null;
      el.wsStatusBadge.textContent = "reconnecting";
      el.wsStatusBadge.className = "badge badge-warn";
      if (isCurrent()) {
        const attempt = ++state.wsReconnectAttempts;
        const baseMs = Math.min(30000, 1000 * Math.pow(2, Math.min(attempt - 1, 5)));
        const jitterMs = Math.floor(Math.random() * 500);
        state.wsReconnectTimer = setTimeout(async () => {
          state.wsReconnectTimer = null;
          if (!isCurrent()) return;
          if (attempt >= 3) {
            try {
              const resp = await fetch("/api/auth/session", { credentials: "same-origin" });
              if (!isCurrent()) return;
              if (resp.status === 401 || resp.status === 403) {
                showAuthGate("Authentication required.");
                return;
              }
            } catch (_) {}
          }
          if (isCurrent()) connectWebSocket(sessionId, state.lastSeq);
        }, baseMs + jitterMs);
      }
    };
  }

  function updateTopbarSessionMeta() {
    const sess = state.activeSession;
    el.sendTurnBtn.disabled = !sess;
    if (!sess) {
      el.activeSessionBadge.textContent = "no session";
      el.activeWsBadge.textContent = "";
      el.activeModelBadge.textContent = "";
      el.cancelTurnBtn.disabled = true;
      return;
    }
    el.activeSessionBadge.textContent = sess.sessionId;
    el.activeWsBadge.textContent = sess.workspaceRoot || "";
    el.activeModelBadge.textContent = [sess.providerProfile, sess.model].filter(Boolean).join("/");
    const active = sess.status === "running" || sess.status === "awaiting_approval";
    el.cancelTurnBtn.disabled = !active;
  }

  function closeStepBuilders() {
    if (state.activeAsst) {
      state.activeAsst.completed = true;
      state.activeAsst = null;
    }
    if (state.activeReason) {
      state.activeReason.completed = true;
      state.activeReason = null;
    }
  }

  function ensureActiveEntry(kind, turnId) {
    const field = kind === "reasoning" ? "activeReason" : "activeAsst";
    if (state[field] && state[field].turnId === turnId && !state[field].completed) {
      return state[field];
    }
    const entry = { kind, turnId, text: "", streamed: false, completed: false };
    state.entries.push(entry);
    state[field] = entry;
    return entry;
  }

  function applyEvent(ev) {
    if (ev.sessionId && ev.sessionId !== state.activeSessionId) return;
    if (ev.seq && ev.seq <= state.lastSeq) return;
    if (ev.seq > state.lastSeq) state.lastSeq = ev.seq;

    const p = ev.payload || {};
    switch (ev.type) {
      case "op.accepted":
        if (p.prompt) {
          state.entries.push({ kind: "user", turnId: ev.turnId, text: p.prompt });
        }
        break;

      case "session.state_changed":
        if (state.activeSession && p.to) {
          state.activeSession.status = p.to;
          updateTopbarSessionMeta();
        }
        refreshSessions().catch(() => {});
        break;

      case "turn.started":
        closeStepBuilders();
        if (state.activeSession) {
          state.activeSession.status = "running";
          if (p.model && !state.activeSession.model) state.activeSession.model = p.model;
          updateTopbarSessionMeta();
        }
        break;

      case "assistant.delta":
        if (p.delta) {
          const kind = p.channel === "reasoning" ? "reasoning" : "assistant";
          const entry = ensureActiveEntry(kind, ev.turnId);
          entry.text += p.delta;
          entry.streamed = true;
        }
        break;

      case "assistant.message":
        if (p.text) {
          if (state.activeAsst && state.activeAsst.turnId === ev.turnId && state.activeAsst.streamed) {
            state.activeAsst.completed = true;
          } else {
            const entry = ensureActiveEntry("assistant", ev.turnId);
            entry.text = p.text;
            entry.completed = true;
          }
        }
        closeStepBuilders();
        break;

      case "tool.proposed":
        closeStepBuilders();
        if (p.callId) {
          let tc = state.toolsByCallId.get(p.callId);
          if (!tc) {
            tc = {
              callId: p.callId,
              tool: p.tool || "tool",
              tier: p.tier ?? 0,
              args: p.args ? JSON.stringify(p.args) : "",
              diffPreview: extractPatchDiffPreview(p.tool, p.args),
              status: "proposed",
              output: "",
              summary: "",
              durationMs: 0,
            };
            state.toolsByCallId.set(p.callId, tc);
            state.entries.push({ kind: "tool", turnId: ev.turnId, tool: tc });
          }
        }
        break;

      case "tool.started":
        if (p.callId) {
          const tc = state.toolsByCallId.get(p.callId);
          if (tc) {
            tc.status = "running";
            tc.sandboxProfile = p.sandboxProfile || "";
          }
        }
        break;

      case "tool.output_delta":
        if (p.callId && p.chunk) {
          const tc = state.toolsByCallId.get(p.callId);
          if (tc && tc.output.length < 24576) {
            tc.output += p.chunk;
          }
        }
        break;

      case "tool.completed":
        if (p.callId) {
          let tc = state.toolsByCallId.get(p.callId);
          if (!tc) {
            tc = { callId: p.callId, tool: p.tool || "tool", tier: 0, args: "", output: "" };
            state.toolsByCallId.set(p.callId, tc);
            state.entries.push({ kind: "tool", turnId: ev.turnId, tool: tc });
          }
          tc.status = p.ok ? "completed" : "failed";
          tc.durationMs = p.durationMs || 0;
          tc.summary = p.summary || "";
          if (!tc.output && p.output) {
            tc.output = typeof p.output === "string" ? p.output : JSON.stringify(p.output, null, 2);
          }
        }
        break;

      case "approval.requested":
        if (p.approvalId) {
          if (!state.pendingApprovals.some((a) => a.approvalId === p.approvalId)) {
            const tc = state.toolsByCallId.get(p.callId);
            state.pendingApprovals.push({
              approvalId: p.approvalId,
              callId: p.callId,
              tool: tc ? tc.tool : "",
              tier: p.tier ?? 1,
              summary: p.summary || "",
              command: p.command || null,
              paths: p.paths || [],
            });
          }
          renderApprovalBanner();
        }
        break;

      case "approval.resolved":
        if (p.approvalId) {
          state.pendingApprovals = state.pendingApprovals.filter((a) => a.approvalId !== p.approvalId);
          renderApprovalBanner();
        }
        break;

      case "security.warning":
        if (p.code === "DEGRADED_SANDBOX" || p.code === "SANDBOX_VIOLATION") {
          el.sandboxBadge.textContent = "DEGRADED";
          el.sandboxBadge.className = "badge badge-danger";
        }
        state.entries.push({
          kind: "warning",
          text: `[${p.code || "SECURITY"}] ${p.message || ""}`,
        });
        break;

      case "turn.usage": {
        const key = ev.turnId || "";
        const agg = state.turnUsage.get(key) || { inputTokens: 0, outputTokens: 0, cachedTokens: 0, provider: "", model: "" };
        agg.inputTokens += p.inputTokens || 0;
        agg.outputTokens += p.outputTokens || 0;
        agg.cachedTokens += p.cachedTokens || 0;
        if (p.provider) agg.provider = p.provider;
        if (p.model) agg.model = p.model;
        state.turnUsage.set(key, agg);
        break;
      }

      case "turn.completed": {
        closeStepBuilders();
        const key = ev.turnId || "";
        const agg = state.turnUsage.get(key);
        state.turnUsage.delete(key);
        const dur = p.durationMs || 0;
        if (agg) {
          state.entries.push({
            kind: "usage",
            text: `Turn completed in ${dur}ms · usage [${agg.provider}/${agg.model}]: in=${agg.inputTokens} out=${agg.outputTokens} cached=${agg.cachedTokens}`,
          });
        } else {
          state.entries.push({ kind: "notice", text: `Turn completed in ${dur}ms` });
        }
        if (state.activeSession) {
          state.activeSession.status = "idle";
          updateTopbarSessionMeta();
        }
        break;
      }

      case "turn.failed":
        closeStepBuilders();
        state.turnUsage.delete(ev.turnId || "");
        state.entries.push({ kind: "error", text: `Error (${p.code || 0}): ${p.message || "turn failed"}` });
        if (state.activeSession) {
          state.activeSession.status = "idle";
          updateTopbarSessionMeta();
        }
        break;

      case "session.compacted":
        state.entries.push({
          kind: "notice",
          text: `Context compacted through seq ${p.compactedThroughSeq} (~${p.estimatedTokensBefore} -> ~${p.estimatedTokensAfter} tokens)`,
        });
        break;

      case "session.rewound":
        state.entries.push({
          kind: "notice",
          text: `Rewound ${p.rewoundTurns} turn(s) to seq ${p.rewoundToSeq}`,
        });
        break;

      case "subagent.started":
        state.entries.push({
          kind: "notice",
          text: `Subagent started [${p.role || "agent"}] ${p.subagentId || ""}: ${p.goal || ""}`,
        });
        refreshAgentsBadge().catch(() => {});
        if (state.drawerMode === "agents") loadAgentsAndSchedulesDrawer();
        break;

      case "subagent.approval_needed":
        if (p.approvalId) {
          if (!state.pendingApprovals.some((a) => a.approvalId === p.approvalId)) {
            state.pendingApprovals.push({
              approvalId: p.approvalId,
              sessionId: p.childSessionId || "",
              subagentId: p.subagentId || "",
              subagentRole: p.subagentRole || "",
              callId: p.callId || "",
              tool: p.tool || "",
              tier: p.tier ?? 1,
              summary: p.summary || "",
              command: p.command || null,
              paths: p.paths || [],
            });
          }
          state.entries.push({
            kind: "notice",
            text: `Subagent ${p.subagentId || ""} (${p.subagentRole || "coder"}) awaiting Tier ${p.tier ?? 1} approval: ${p.summary || ""}`,
          });
          renderApprovalBanner();
          refreshAgentsBadge().catch(() => {});
        }
        break;

      case "subagent.approval_resolved":
        if (p.approvalId) {
          state.pendingApprovals = state.pendingApprovals.filter((a) => a.approvalId !== p.approvalId);
          renderApprovalBanner();
        }
        break;

      case "subagent.completed":
        state.pendingApprovals = state.pendingApprovals.filter((a) => a.subagentId !== p.subagentId);
        renderApprovalBanner();
        state.entries.push({
          kind: "notice",
          text: `Subagent completed [${p.role || "agent"}] ${p.subagentId || ""}: ${p.summary || "done"}`,
        });
        refreshAgentsBadge().catch(() => {});
        if (state.drawerMode === "agents") loadAgentsAndSchedulesDrawer();
        break;

      case "subagent.failed":
        state.pendingApprovals = state.pendingApprovals.filter((a) => a.subagentId !== p.subagentId);
        renderApprovalBanner();
        state.entries.push({
          kind: "error",
          text: `Subagent failed [${p.role || "agent"}] ${p.subagentId || ""}: ${p.error || "failed"}`,
        });
        refreshAgentsBadge().catch(() => {});
        if (state.drawerMode === "agents") loadAgentsAndSchedulesDrawer();
        break;

      case "subagent.cancelled":
        state.pendingApprovals = state.pendingApprovals.filter((a) => a.subagentId !== p.subagentId);
        renderApprovalBanner();
        state.entries.push({
          kind: "notice",
          text: `Subagent cancelled [${p.role || "agent"}] ${p.subagentId || ""}: ${p.reason || "cancelled"}`,
        });
        refreshAgentsBadge().catch(() => {});
        if (state.drawerMode === "agents") loadAgentsAndSchedulesDrawer();
        break;
    }

    scheduleTranscriptRender();
  }

  function scheduleTranscriptRender() {
    if (state.transcriptFrame !== null) return;
    state.transcriptFrame = requestAnimationFrame(() => {
      state.transcriptFrame = null;
      renderTranscript();
    });
  }

  function renderTranscript() {
    const scrollTop = el.transcript.scrollTop;
    const atBottom = el.transcript.scrollHeight - scrollTop - el.transcript.clientHeight <= 16;
    el.transcript.textContent = "";
    if (state.entries.length === 0) {
      const empty = document.createElement("div");
      empty.className = "empty-state muted";
      empty.textContent = "Session ready. Paste a prompt or task below, or use @file for workspace context.";
      el.transcript.appendChild(empty);
      return;
    }

    for (const e of state.entries) {
      if (e.kind === "reasoning") {
        if (!e.text.trim()) continue;
        const div = document.createElement("div");
        div.className = "entry entry-reasoning";
        div.textContent = state.showReasoning
          ? "Reasoning:\n" + e.text.trim()
          : `Reasoning (${e.text.trim().length} chars — toggle Reasoning to expand)`;
        el.transcript.appendChild(div);
        continue;
      }

      if (e.kind === "user" || e.kind === "assistant") {
        if (!e.text.trim()) continue;
        const div = document.createElement("div");
        div.className = "entry " + (e.kind === "user" ? "entry-user" : "entry-assistant");
        const lbl = document.createElement("div");
        lbl.className = "entry-label";
        lbl.textContent = e.kind === "user" ? "You" : "vask";
        const body = document.createElement("div");
        body.className = "entry-text";
        body.textContent = e.text;
        div.appendChild(lbl);
        div.appendChild(body);
        el.transcript.appendChild(div);
        continue;
      }

      if (e.kind === "tool" && e.tool) {
        const tc = e.tool;
        const card = document.createElement("div");
        card.className = "entry tool-card";

        const hdr = document.createElement("div");
        hdr.className = "tool-card-header";

        const statusBadge = document.createElement("span");
        statusBadge.className =
          tc.status === "completed" ? "badge badge-ok" :
          tc.status === "failed" ? "badge badge-danger" : "badge badge-warn";
        const glyph = tc.status === "completed" ? "✓ " : tc.status === "running" ? "◈ " : "";
        statusBadge.textContent = glyph + tc.status.toUpperCase();

        const title = document.createElement("strong");
        title.textContent = `${tc.tool} [T${tc.tier}]`;

        const meta = document.createElement("span");
        meta.className = "muted";
        meta.textContent = [tc.args, tc.summary, tc.durationMs ? tc.durationMs + "ms" : ""].filter(Boolean).join(" · ");

        hdr.appendChild(statusBadge);
        hdr.appendChild(title);
        hdr.appendChild(meta);
        card.appendChild(hdr);

        if (Array.isArray(tc.diffPreview) && tc.diffPreview.length > 0) {
          const diffEl = document.createElement("div");
          diffEl.className = "diff-block";
          for (const line of tc.diffPreview) {
            const row = document.createElement("div");
            if (line.startsWith("+") && !line.startsWith("+++")) row.className = "diff-add";
            else if (line.startsWith("-") && !line.startsWith("---")) row.className = "diff-del";
            else if (line.startsWith("@@")) row.className = "diff-hunk";
            row.textContent = line;
            diffEl.appendChild(row);
          }
          card.appendChild(diffEl);
        }

        if (tc.output) {
          const pre = document.createElement("pre");
          pre.className = "tool-output";
          pre.textContent = tc.output;
          card.appendChild(pre);
        }
        el.transcript.appendChild(card);
        continue;
      }

      const div = document.createElement("div");
      div.className = "entry entry-" + e.kind;
      div.textContent = e.text;
      el.transcript.appendChild(div);
    }

    el.transcript.scrollTop = atBottom ? el.transcript.scrollHeight : scrollTop;
  }

  function renderApprovalBanner() {
    if (state.pendingApprovals.length === 0) {
      el.approvalBanner.classList.add("hidden");
      return;
    }
    const ap = state.pendingApprovals[0];
    el.approvalBanner.classList.remove("hidden");
    const isTier2 = (ap.tier || 0) >= 2;
    el.approvalTierBadge.textContent = isTier2 ? `TIER ${ap.tier} ELEVATED` : `TIER ${ap.tier} WORKSPACE`;
    el.approvalTierBadge.className = isTier2 ? "badge badge-danger" : "badge badge-warn";
    const subTag = ap.subagentId ? `[subagent:${ap.subagentRole || "agent"}] ` : "";
    el.approvalTool.textContent = subTag + (ap.tool || "");
    el.approvalSummary.textContent = ap.summary || "";

    const detailLines = [];
    if (ap.command) detailLines.push("Command: " + ap.command);
    if (Array.isArray(ap.paths) && ap.paths.length > 0) detailLines.push("Paths: " + ap.paths.join(", "));
    el.approvalDetails.textContent = detailLines.join("\n");

    el.approveSessionBtn.disabled = isTier2;
    el.tier2Note.classList.toggle("hidden", !isTier2);
  }

  async function decideApproval(decision) {
    if (!state.activeSessionId || state.pendingApprovals.length === 0) return;
    const ap = state.pendingApprovals[0];
    const targetSession = ap.sessionId || state.activeSessionId;
    await apiFetch(`/api/sessions/${encodeURIComponent(targetSession)}/approvals/${encodeURIComponent(ap.approvalId)}`, {
      method: "POST",
      body: JSON.stringify({ decision }),
    });
  }

  async function refreshAgentsBadge() {
    if (!el.agentsBadge) return;
    const q = state.activeSessionId ? `?sessionId=${encodeURIComponent(state.activeSessionId)}` : "";
    const [subRes, schedRes] = await Promise.all([
      apiFetch(`/api/subagents${q}`, { method: "GET" }).catch(() => ({ subagents: [] })),
      apiFetch("/api/schedules", { method: "GET" }).catch(() => ({ schedules: [] })),
    ]);
    const subs = subRes.subagents || [];
    const activeSubs = subs.filter((s) => s.status === "queued" || s.status === "running" || s.status === "awaiting_approval").length;
    const enabledScheds = (schedRes.schedules || []).filter((s) => s.enabled).length;
    el.agentsBadge.textContent = `${activeSubs}/${subs.length} agents · ${enabledScheds} sched`;
    el.agentsBadge.className = activeSubs > 0 ? "badge badge-warn" : "badge badge-muted";
  }

  async function loadAgentsAndSchedulesDrawer() {
    state.drawerMode = "agents";
    el.drawerTitle.textContent = "Subagents & Schedules";
    el.sideDrawer.classList.remove("hidden");
    el.drawerBody.textContent = "Loading subagents and schedules...";
    const q = state.activeSessionId ? `?sessionId=${encodeURIComponent(state.activeSessionId)}` : "";
    try {
      const [subRes, schedRes] = await Promise.all([
        apiFetch(`/api/subagents${q}`, { method: "GET" }),
        apiFetch("/api/schedules", { method: "GET" }),
      ]);
      el.drawerBody.textContent = "";

      const subHdr = document.createElement("div");
      subHdr.className = "section-label";
      subHdr.textContent = state.activeSessionId ? "Session Subagents" : "Subagents";
      el.drawerBody.appendChild(subHdr);

      const subs = subRes.subagents || [];
      if (subs.length === 0) {
        const empty = document.createElement("div");
        empty.className = "muted";
        empty.textContent = "No subagents in this session.";
        el.drawerBody.appendChild(empty);
      } else {
        for (const sa of subs) {
          const card = document.createElement("div");
          card.className = "info-card";
          const top = document.createElement("div");
          top.className = "session-item-top";
          const title = document.createElement("strong");
          title.textContent = `${sa.role} · ${sa.id}`;
          const badge = document.createElement("span");
          badge.className = statusBadgeClass(sa.status);
          badge.textContent = sa.status;
          top.appendChild(title);
          top.appendChild(badge);
          card.appendChild(top);

          const goal = document.createElement("div");
          goal.className = "muted";
          goal.textContent = sa.goal;
          card.appendChild(goal);

          if (sa.summary) {
            const sum = document.createElement("div");
            sum.className = "muted";
            sum.textContent = "Summary: " + sa.summary;
            card.appendChild(sum);
          }

          const actions = document.createElement("div");
          actions.className = "approval-actions";
          const openBtn = document.createElement("button");
          openBtn.type = "button";
          openBtn.className = "btn btn-ghost btn-sm";
          openBtn.textContent = "Open Child";
          openBtn.addEventListener("click", () => selectSession(sa.childSessionId));
          actions.appendChild(openBtn);

          if (sa.status === "queued" || sa.status === "running" || sa.status === "awaiting_approval") {
            const cancelBtn = document.createElement("button");
            cancelBtn.type = "button";
            cancelBtn.className = "btn btn-danger btn-sm";
            cancelBtn.textContent = "Cancel";
            cancelBtn.addEventListener("click", async () => {
              await apiFetch(`/api/subagents/${encodeURIComponent(sa.id)}/cancel`, { method: "POST", body: "{}" });
              loadAgentsAndSchedulesDrawer();
              refreshAgentsBadge().catch(() => {});
            });
            actions.appendChild(cancelBtn);
          }
          card.appendChild(actions);
          el.drawerBody.appendChild(card);
        }
      }

      const schedHdr = document.createElement("div");
      schedHdr.className = "section-label";
      schedHdr.style.marginTop = "12px";
      schedHdr.textContent = "Schedules";
      el.drawerBody.appendChild(schedHdr);

      const scheds = schedRes.schedules || [];
      if (scheds.length === 0) {
        const empty = document.createElement("div");
        empty.className = "muted";
        empty.textContent = "No schedules configured.";
        el.drawerBody.appendChild(empty);
      } else {
        for (const sc of scheds) {
          const card = document.createElement("div");
          card.className = "info-card";
          const top = document.createElement("div");
          top.className = "session-item-top";
          const title = document.createElement("strong");
          title.textContent = `${sc.name} (${sc.cronExpr})`;
          const badge = document.createElement("span");
          badge.className = sc.enabled ? "badge badge-ok" : "badge badge-muted";
          badge.textContent = sc.enabled ? (sc.lastStatus || "enabled") : "disabled";
          top.appendChild(title);
          top.appendChild(badge);
          card.appendChild(top);

          const meta = document.createElement("div");
          meta.className = "muted";
          meta.textContent = `${sc.workspaceRoot} · approval:${sc.approvalMode}`;
          card.appendChild(meta);

          const actions = document.createElement("div");
          actions.className = "approval-actions";
          const runBtn = document.createElement("button");
          runBtn.type = "button";
          runBtn.className = "btn btn-primary btn-sm";
          runBtn.textContent = "Run Now";
          runBtn.addEventListener("click", async () => {
            const r = await apiFetch(`/api/schedules/${encodeURIComponent(sc.id)}/run`, { method: "POST", body: "{}" });
            await refreshSessions();
            if (r.sessionId) selectSession(r.sessionId);
          });
          const toggleBtn = document.createElement("button");
          toggleBtn.type = "button";
          toggleBtn.className = "btn btn-ghost btn-sm";
          toggleBtn.textContent = sc.enabled ? "Disable" : "Enable";
          toggleBtn.addEventListener("click", async () => {
            await apiFetch(`/api/schedules/${encodeURIComponent(sc.id)}/toggle`, {
              method: "POST",
              body: JSON.stringify({ enabled: !sc.enabled }),
            });
            loadAgentsAndSchedulesDrawer();
            refreshAgentsBadge().catch(() => {});
          });
          actions.appendChild(runBtn);
          actions.appendChild(toggleBtn);
          card.appendChild(actions);
          el.drawerBody.appendChild(card);
        }
      }
    } catch (err) {
      el.drawerBody.textContent = "Failed to load agents/schedules: " + err.message;
    }
  }

  async function loadDiffDrawer() {
    if (!state.activeSessionId) return;
    state.drawerMode = "diff";
    el.drawerTitle.textContent = "Workspace Diff";
    el.sideDrawer.classList.remove("hidden");
    el.drawerBody.textContent = "Loading diff...";
    const generation = state.sessionGeneration;
    try {
      const res = await apiFetch(`/api/sessions/${encodeURIComponent(state.activeSessionId)}/diff`, { method: "GET" });
      if (state.sessionGeneration !== generation || state.drawerMode !== "diff") return;
      el.drawerBody.textContent = "";

      const meta = document.createElement("div");
      meta.className = "muted";
      meta.textContent = `Source: ${res.source || "none"}${res.truncated ? " (truncated)" : ""}`;
      el.drawerBody.appendChild(meta);

      if (Array.isArray(res.files) && res.files.length > 0) {
        for (const f of res.files) {
          const item = document.createElement("div");
          item.className = "info-card";
          item.textContent = `${f.status.toUpperCase()}: ${f.path}`;
          el.drawerBody.appendChild(item);
        }
      }

      const pre = document.createElement("div");
      pre.className = "diff-block";
      if (!res.diff) {
        pre.textContent = "No workspace changes in this session.";
      } else {
        for (const line of res.diff.split("\n")) {
          const span = document.createElement("div");
          if (line.startsWith("+") && !line.startsWith("+++")) span.className = "diff-add";
          else if (line.startsWith("-") && !line.startsWith("---")) span.className = "diff-del";
          else if (line.startsWith("@@")) span.className = "diff-hunk";
          span.textContent = line;
          pre.appendChild(span);
        }
      }
      el.drawerBody.appendChild(pre);
    } catch (err) {
      if (state.sessionGeneration !== generation || state.drawerMode !== "diff") return;
      el.drawerBody.textContent = "Failed to load diff: " + err.message;
    }
  }

  async function loadModelsAndMCPDrawer() {
    state.drawerMode = "models";
    el.drawerTitle.textContent = "Models & MCP Status";
    el.sideDrawer.classList.remove("hidden");
    el.drawerBody.textContent = "Loading models and MCP servers...";
    const wsQuery = state.activeSession && state.activeSession.workspaceRoot
      ? "?workspaceRoot=" + encodeURIComponent(state.activeSession.workspaceRoot)
      : "";
    try {
      const [models, mcp] = await Promise.all([
        apiFetch("/api/models" + wsQuery, { method: "GET" }),
        apiFetch("/api/mcp" + wsQuery, { method: "GET" }),
      ]);
      el.drawerBody.textContent = "";

      const modelHdr = document.createElement("div");
      modelHdr.className = "section-label";
      modelHdr.textContent = `Profiles (default: ${models.defaultProfile}/${models.defaultModel})`;
      el.drawerBody.appendChild(modelHdr);

      for (const p of models.profiles || []) {
        const card = document.createElement("div");
        card.className = "info-card";
        const title = document.createElement("strong");
        title.textContent = `${p.name}${p.default ? " *" : ""}`;
        const sub = document.createElement("div");
        sub.className = "muted";
        sub.textContent = `${p.provider} · ${p.model}${p.localOnly ? " · local-only" : ""}`;
        card.appendChild(title);
        card.appendChild(sub);
        el.drawerBody.appendChild(card);
      }

      const ollamaCard = document.createElement("div");
      ollamaCard.className = "info-card";
      ollamaCard.textContent = models.ollamaReachable
        ? `Ollama (${models.ollamaBaseUrl}): reachable (${(models.ollamaModels || []).length} models)`
        : `Ollama (${models.ollamaBaseUrl}): unreachable (${models.ollamaError || "offline"})`;
      el.drawerBody.appendChild(ollamaCard);

      const mcpRow = document.createElement("div");
      mcpRow.className = "drawer-header";
      mcpRow.style.padding = "6px 0";
      mcpRow.style.border = "0";
      const mcpHdr = document.createElement("div");
      mcpHdr.className = "section-label";
      mcpHdr.textContent = "MCP Servers";
      const reloadBtn = document.createElement("button");
      reloadBtn.type = "button";
      reloadBtn.className = "btn btn-ghost btn-sm";
      reloadBtn.textContent = "Reload MCP";
      reloadBtn.addEventListener("click", async () => {
        try {
          await apiFetch("/api/mcp/reload", {
            method: "POST",
            body: JSON.stringify({ workspaceRoot: state.activeSession ? state.activeSession.workspaceRoot : "" }),
          });
          loadModelsAndMCPDrawer();
        } catch (err) {
          state.entries.push({ kind: "error", text: `MCP reload failed: ${err.message}` });
          renderTranscript();
        }
      });
      mcpRow.appendChild(mcpHdr);
      mcpRow.appendChild(reloadBtn);
      el.drawerBody.appendChild(mcpRow);

      if (!mcp.servers || mcp.servers.length === 0) {
        const none = document.createElement("div");
        none.className = "muted";
        none.textContent = "No MCP servers configured.";
        el.drawerBody.appendChild(none);
      } else {
        for (const srv of mcp.servers) {
          const card = document.createElement("div");
          card.className = "info-card";
          const top = document.createElement("strong");
          top.textContent = `${srv.name} (${srv.status})`;
          const sub = document.createElement("div");
          sub.className = "muted";
          sub.textContent = `${srv.transport} · ${srv.source} · trusted=${srv.trusted} · ${(srv.tools || []).length} tools`;
          card.appendChild(top);
          card.appendChild(sub);
          if (srv.lastError || srv.untrustedReason) {
            const note = document.createElement("div");
            note.className = "error-text";
            note.textContent = srv.lastError || srv.untrustedReason;
            card.appendChild(note);
          }
          el.drawerBody.appendChild(card);
        }
      }
    } catch (err) {
      el.drawerBody.textContent = "Failed to load models/MCP: " + err.message;
    }
  }

  el.loginForm.addEventListener("submit", async (e) => {
    e.preventDefault();
    el.loginError.classList.add("hidden");
    try {
      const res = await fetch("/api/auth/login", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ token: el.tokenInput.value.trim() }),
      });
      if (!res.ok) {
        const data = await res.json().catch(() => ({}));
        throw new Error((data.error && data.error.message) || "Invalid token");
      }
      el.tokenInput.value = "";
      showAppShell();
      await loadInitialData();
    } catch (err) {
      el.loginError.textContent = err.message;
      el.loginError.classList.remove("hidden");
    }
  });

  el.logoutBtn.addEventListener("click", async () => {
    await fetch("/api/auth/logout", { method: "POST", credentials: "same-origin" }).catch(() => {});
    showAuthGate("");
  });

  el.refreshSessionsBtn.addEventListener("click", () => refreshSessions().catch(() => {}));

  el.newSessionForm.addEventListener("submit", async (e) => {
    e.preventDefault();
    try {
      const res = await apiFetch("/api/sessions", {
        method: "POST",
        body: JSON.stringify({
          workspaceRoot: el.newWsInput.value.trim(),
          title: el.newTitleInput.value.trim(),
          providerProfile: el.newProfileSelect.value,
          model: el.newModelInput.value.trim(),
          approvalPolicy: el.newApprovalSelect.value,
        }),
      });
      el.newTitleInput.value = "";
      await refreshSessions();
      selectSession(res.sessionId);
    } catch (err) {
      state.entries.push({ kind: "error", text: `Create session failed: ${err.message}` });
      renderTranscript();
    }
  });

  el.composerForm.addEventListener("submit", async (e) => {
    e.preventDefault();
    const prompt = el.promptInput.value.trim();
    if (!prompt || !state.activeSession) return;
    const sessionId = state.activeSessionId;
    const generation = state.sessionGeneration;
    el.promptInput.value = "";
    try {
      const mode = el.modeSelect ? el.modeSelect.value : "code";
      await apiFetch(`/api/sessions/${encodeURIComponent(sessionId)}/turns`, {
        method: "POST",
        body: JSON.stringify({ prompt, mode }),
      });
    } catch (err) {
      if (state.sessionGeneration !== generation) return;
      if (!el.promptInput.value) el.promptInput.value = prompt;
      state.entries.push({ kind: "error", text: `Submit turn failed: ${err.message}` });
      renderTranscript();
    }
  });

  function extractPatchDiffPreview(tool, args) {
    if (tool !== "fs_patch" || !args || !Array.isArray(args.operations)) return [];
    const out = [];
    const maxLines = 16;
    const add = (line) => {
      if (out.length < maxLines) out.push(line);
    };
    for (const op of args.operations) {
      if (out.length >= maxLines) break;
      if (op.op === "create") {
        add(`+++ b/${op.path} (new file)`);
        if (typeof op.content === "string") {
          for (const l of op.content.replace(/\n$/, "").split("\n")) add("+" + l);
        }
      } else if (op.op === "replace") {
        add(`--- a/${op.path}`);
        add(`+++ b/${op.path}`);
        for (const h of op.hunks || []) {
          add(`@@ -${h.oldStart || 1},${h.oldLines || 0} @@`);
          if (h.oldText) for (const l of h.oldText.replace(/\n$/, "").split("\n")) add("-" + l);
          if (h.newText) for (const l of h.newText.replace(/\n$/, "").split("\n")) add("+" + l);
        }
      } else if (op.op === "delete") {
        add(`--- a/${op.path} (deleted)`);
      } else if (op.op === "rename") {
        add(`rename ${op.path} -> ${op.newPath || ""}`);
      }
    }
    return out;
  }

  el.promptInput.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && !e.shiftKey && !e.altKey) {
      e.preventDefault();
      el.composerForm.requestSubmit();
    }
  });

  el.cancelTurnBtn.addEventListener("click", async () => {
    if (!state.activeSessionId) return;
    try {
      await apiFetch(`/api/sessions/${encodeURIComponent(state.activeSessionId)}/cancel`, {
        method: "POST",
        body: JSON.stringify({}),
      });
    } catch (err) {
      state.entries.push({ kind: "error", text: `Cancel failed: ${err.message}` });
      renderTranscript();
    }
  });

  el.approveOnceBtn.addEventListener("click", () => decideApproval("allow_once").catch(() => {}));
  el.approveSessionBtn.addEventListener("click", () => decideApproval("allow_session").catch(() => {}));
  el.denyBtn.addEventListener("click", () => decideApproval("deny").catch(() => {}));

  el.toggleReasoningBtn.addEventListener("click", () => {
    state.showReasoning = !state.showReasoning;
    el.toggleReasoningBtn.textContent = "Reasoning: " + (state.showReasoning ? "On" : "Off");
    renderTranscript();
  });

  el.diffDrawerBtn.addEventListener("click", () => loadDiffDrawer());
  if (el.agentsDrawerBtn) el.agentsDrawerBtn.addEventListener("click", () => loadAgentsAndSchedulesDrawer());
  el.modelsDrawerBtn.addEventListener("click", () => loadModelsAndMCPDrawer());
  el.drawerRefreshBtn.addEventListener("click", () => {
    if (state.drawerMode === "diff") loadDiffDrawer();
    else if (state.drawerMode === "models") loadModelsAndMCPDrawer();
    else if (state.drawerMode === "agents") loadAgentsAndSchedulesDrawer();
  });
  el.drawerCloseBtn.addEventListener("click", () => {
    state.drawerMode = "";
    el.sideDrawer.classList.add("hidden");
  });

  bootstrap();
})();
