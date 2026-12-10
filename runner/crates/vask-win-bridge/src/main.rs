use std::io::{self, BufReader, BufWriter};
use std::process::ExitCode;
use vask_win_bridge::backend::{init_dpi_awareness, platform_backend};
use vask_win_bridge::policy::ProcessPolicy;
use vask_win_bridge::protocol::PROTOCOL_VERSION;
use vask_win_bridge::server::McpBridgeServer;

fn main() -> ExitCode {
    init_dpi_awareness();

    let mut allow_processes_csv: Option<String> = None;
    let mut show_version = false;
    let mut show_health = false;

    let mut args = std::env::args_os().skip(1);
    while let Some(raw_arg) = args.next() {
        let Ok(arg) = raw_arg.into_string() else {
            eprintln!("vask-win-bridge: non-UTF-8 CLI argument rejected");
            return ExitCode::from(2);
        };
        if arg == "--help" || arg == "-h" {
            println!(
                "Usage: vask-win-bridge [--allow-processes <process,...>] [--health | --version]\n\nWithout a reporting flag, serve MCP over stdin/stdout."
            );
            return ExitCode::SUCCESS;
        } else if arg == "--version" {
            show_version = true;
        } else if arg == "--health" {
            show_health = true;
        } else if let Some(val) = arg.strip_prefix("--allow-processes=") {
            allow_processes_csv = Some(val.to_string());
        } else if arg == "--allow-processes" {
            let Some(raw_val) = args.next() else {
                eprintln!("vask-win-bridge: --allow-processes requires a value");
                return ExitCode::from(2);
            };
            let Ok(val) = raw_val.into_string() else {
                eprintln!("vask-win-bridge: non-UTF-8 --allow-processes value rejected");
                return ExitCode::from(2);
            };
            allow_processes_csv = Some(val);
        } else {
            eprintln!("vask-win-bridge: unknown argument {arg:?}");
            return ExitCode::from(2);
        }
    }

    if show_version {
        println!(
            "vask-win-bridge {} (mcp {PROTOCOL_VERSION})",
            env!("CARGO_PKG_VERSION")
        );
        return ExitCode::SUCCESS;
    }

    let policy = if let Some(csv) = allow_processes_csv.as_deref() {
        if csv.split(',').all(|s| s.trim().is_empty()) {
            eprintln!("vask-win-bridge: --allow-processes must contain at least one process name");
            return ExitCode::from(2);
        }
        ProcessPolicy::from_allowlist_csv(Some(csv))
    } else {
        ProcessPolicy::from_allowlist_csv(None)
    };
    if show_health {
        println!(
            "ok vask-win-bridge={} mcp={} platform={} allowlist={}",
            env!("CARGO_PKG_VERSION"),
            PROTOCOL_VERSION,
            std::env::consts::OS,
            policy.has_allowlist()
        );
        return ExitCode::SUCCESS;
    }

    let stdin = io::stdin();
    let reader = BufReader::new(stdin.lock());
    let writer = BufWriter::new(io::stdout());

    let mut server = McpBridgeServer::new(platform_backend(), policy);
    if let Err(err) = server.serve(reader, writer) {
        eprintln!("vask-win-bridge: fatal stdio MCP error: {err}");
        return ExitCode::FAILURE;
    }
    ExitCode::SUCCESS
}
