# Use vask in VS Code and Cursor

Open the folder in the environment where you installed vask. For WSL, open a WSL window and run the extension there. Check `vask --version` and `vask acp --help` in the integrated terminal. Run `vask init` once to choose a provider.

## Start an interactive task

In either editor, save this as `.vscode/tasks.json` or add the task to your existing tasks array. Choose **Tasks → Run Task → vask**. The process runs in the workspace folder, so paths containing spaces need no shell quoting.

```json
{
  "version": "2.0.0",
  "tasks": [{
    "label": "vask",
    "type": "process",
    "command": "vask",
    "args": ["--approval", "ask"],
    "options": { "cwd": "${workspaceFolder}" },
    "problemMatcher": []
  }]
}
```

## Connect over stdio

In VS Code install [ACP Client](https://github.com/formulahendry/vscode-acp) (`formulahendry.acp-client`). In Cursor use the same settings when that extension is available. Merge this entry into your user settings JSON.

```json
{
  "acp.agents": {
    "vask": {
      "command": "vask",
      "args": ["acp", "--approval", "ask"],
      "env": {}
    }
  }
}
```

Select **vask** in the ACP panel, connect and start a conversation. Ask for a summary of README.md. Review permission requests in the client. For another ACP client, set the executable to `vask` and pass `acp`, `--approval`, and `ask` as separate arguments. Add `--provider`, `anthropic` to select a configured profile.

If the extension cannot find vask, use the absolute path from `command -v vask`. Keep keys in the daemon vault. The editor owns stdin and stdout for newline-delimited JSON-RPC. Running `vask acp` by hand waits for a client. Use the task for an interactive prompt.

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

---

## Obsidian Atelier Color Tokens

Use these values when mapping ACP tool calls, diff hunks, and approval prompts to your editor theme. The editor controls the appearance of ACP events.

| Token | Hex | Role |
| :--- | :--- | :--- |
| `ObsidianVoid` | `#0B0B0E` | Primary canvas |
| `VelvetPlinth` | `#16151C` | Elevated panels, cards, and composer |
| `ImperialGarnet` | `#3B0712` | Tint for active surfaces |
| `CrimsonRose` | `#D9386A` | Focus, selection, Tier 2 alerts, and diff deletions (`-`) |
| `ChampagneBronze` | `#D4AF7A` | Keybindings, active modes, and prompt gutters |
| `VerdigrisMint` | `#5EEAD4` | Landlock, connected MCPs, healthy status, and diff additions (`+`) |
| `AlabasterSilk` | `#EDEAE6` | Primary text, with over 14:1 contrast on both canvas and elevated surfaces |
| `ArchitecturalAsh` | `#9E9BA4` | Secondary text, timestamps, and Tier 0 labels |

Pair Verdigris Mint with the `#13382E` status fill. Use `#32303C` for hairline borders.
