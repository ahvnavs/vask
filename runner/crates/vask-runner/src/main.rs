use std::io::{self, BufReader, BufWriter};
use std::process::ExitCode;
use vask_runner::ipc::PROTOCOL_VERSION;
use vask_runner::server::RunnerServer;

fn main() -> ExitCode {
    let mut allow_degraded_sandbox = false;
    let mut show_version = false;
    let mut show_health = false;

    for raw in std::env::args_os().skip(1) {
        let Ok(arg) = raw.into_string() else {
            eprintln!("vask-runner: non-UTF-8 CLI argument rejected");
            return ExitCode::from(2);
        };
        match arg.as_str() {
            "-h" | "--help" => {
                println!(
                    "Usage: vask-runner [--allow-degraded-sandbox | --health | --version]\n\nWithout flags, serve versioned JSON-RPC over stdin/stdout."
                );
                return ExitCode::SUCCESS;
            }
            "--allow-degraded-sandbox" => allow_degraded_sandbox = true,
            "--version" => show_version = true,
            "--health" => show_health = true,
            other => {
                eprintln!("vask-runner: unknown argument {other:?}");
                return ExitCode::from(2);
            }
        }
    }

    if show_version {
        println!(
            "vask-runner {} (commit={} ipc={PROTOCOL_VERSION})",
            env!("CARGO_PKG_VERSION"),
            env!("VASK_GIT_COMMIT")
        );
        return ExitCode::SUCCESS;
    }

    if show_health {
        let probe = vask_sandbox::probe_sandbox();
        println!(
            "ok vask-runner={} commit={} ipc={} landlockAbi={} seccomp={} gitReadOnlyProtected={} netNamespace={}",
            env!("CARGO_PKG_VERSION"),
            env!("VASK_GIT_COMMIT"),
            PROTOCOL_VERSION,
            probe.capabilities.landlock_abi,
            probe.capabilities.seccomp,
            probe.capabilities.git_read_only_protected,
            probe.capabilities.net_namespace
        );
        return ExitCode::SUCCESS;
    }

    let stdin = io::stdin();
    let reader = BufReader::new(stdin.lock());
    let writer = BufWriter::new(io::stdout());

    let mut server = RunnerServer::new(allow_degraded_sandbox);
    if let Err(err) = server.serve(reader, writer) {
        eprintln!("vask-runner: fatal stdio IPC error: {err}");
        return ExitCode::FAILURE;
    }
    ExitCode::SUCCESS
}
