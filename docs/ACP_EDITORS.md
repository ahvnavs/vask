# Editor ACP Integration Guide

`vask acp` exposes an Agent Client Protocol (ACP) server over standard input/output (`stdio`), allowing editors and IDEs to connect directly to `vaskd` with full Landlock/seccomp sandboxing and vault-backed credentials.

## Supported Flags

`vask acp` accepts:
- `--provider <name>`: Override the default provider or profile (for example, `gemini`, `groq`, `mistral`, `ollama`).
- `--model <name>`: Override the default model.
- `--approval <ask|auto>`: Set the default approval policy (`ask` prompts before Tier 1/2 actions; `auto` auto-approves within sandbox boundaries).

*(Note: Default execution `mode`—`code`, `plan`, `architect`, or `ask`—is configured per workspace in `vask.toml` or `.vask/vask.toml`.)*

---

## Neovim (`avante.nvim` / `codecompanion.nvim`)

Configure `vask acp` as a stdio ACP agent in your Neovim plugin setup:

```lua
-- Example ACP adapter configuration for Neovim
require("codecompanion").setup({
  adapters = {
    acp = {
      vask = function()
        return require("codecompanion.adapters").extend("acp", {
          commands = {
            default = {
              "vask",
              "acp",
              "--provider", "gemini",
              "--approval", "ask",
            },
          },
        })
      end,
    },
  },
})
```

---

## Zed

Add `vask` to your Zed `settings.json` (`~/.config/zed/settings.json`) under `agent_servers`:

```json
{
  "agent_servers": {
    "vask": {
      "command": "vask",
      "args": [
        "acp",
        "--provider",
        "gemini",
        "--approval",
        "ask"
      ]
    }
  }
}
```

---

## JetBrains IDEs (IntelliJ IDEA, GoLand, RustRover)

In **Settings → Tools → AI Assistant / Agent Client Protocol**, add a custom stdio ACP server:

- **Name:** `vask`
- **Command:** `vask`
- **Arguments:** `acp --provider gemini --approval ask`
- **Transport:** `stdio`

Or in `.idea/acp.json`:

```json
{
  "servers": {
    "vask": {
      "command": "vask",
      "args": ["acp", "--provider", "gemini", "--approval", "ask"],
      "transport": "stdio"
    }
  }
}
```
