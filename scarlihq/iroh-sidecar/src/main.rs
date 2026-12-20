//! scarlix-iroh-sidecar — v21.4 slice B skeleton. UNVERIFIED: not
//! compiled yet (no Rust toolchain in the authoring environment).
//! The framed local protocol and config validation below are real
//! std-only code; every iroh call is behind the `iroh-transport`
//! feature and marked TODO(iroh) to be checked against the pinned
//! iroh release at first build. Without the feature the binary
//! validates its arguments and refuses to serve (fail-closed) —
//! it must never silently pretend to transport anything.

use std::env;
use std::process::ExitCode;

pub const ALPN: &[u8] = b"scarlix/fabric/1";
pub const PROTOCOL_VERSION: u32 = 1;
pub const MAX_FRAME: usize = 1 << 20; // mirrors fabric.MaxSidecarFrame

#[derive(Debug, PartialEq)]
enum Relay {
    Disabled,
    SelfHosted(String),
    Public,
}

fn parse_relay(s: &str) -> Result<Relay, String> {
    match s {
        "" | "disabled" => Ok(Relay::Disabled),
        "public" => Ok(Relay::Public),
        _ => match s.strip_prefix("self-hosted:") {
            Some(url) if url.starts_with("https://") && url.len() > 8 => {
                Ok(Relay::SelfHosted(url.trim_end_matches('/').to_string()))
            }
            _ => Err(format!(
                "relay policy {s:?} refused (disabled|self-hosted:<https-url>|public)"
            )),
        },
    }
}

fn valid_node_id(s: &str) -> bool {
    s.len() == 64
        && s.bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

/// Read one length-prefixed frame. Refuses empty/oversize frames —
/// the same cap the Go side enforces.
#[allow(dead_code)]
fn read_frame(r: &mut impl std::io::Read) -> std::io::Result<Vec<u8>> {
    let mut hdr = [0u8; 4];
    r.read_exact(&mut hdr)?;
    let n = u32::from_be_bytes(hdr) as usize;
    if n == 0 || n > MAX_FRAME {
        return Err(std::io::Error::new(
            std::io::ErrorKind::InvalidData,
            format!("frame length {n} refused (cap {MAX_FRAME})"),
        ));
    }
    let mut buf = vec![0u8; n];
    r.read_exact(&mut buf)?;
    Ok(buf)
}

#[allow(dead_code)]
fn write_frame(w: &mut impl std::io::Write, payload: &[u8]) -> std::io::Result<()> {
    if payload.is_empty() || payload.len() > MAX_FRAME {
        return Err(std::io::Error::new(
            std::io::ErrorKind::InvalidData,
            "frame length refused",
        ));
    }
    w.write_all(&(payload.len() as u32).to_be_bytes())?;
    w.write_all(payload)
}

struct Config {
    mode: String, // "dial" | "serve"
    socket: Option<String>,
    agent: Option<String>,
    allow_cp: Option<String>,
    relay: Relay,
    key_path: Option<String>,
}

fn parse_args(args: &[String]) -> Result<Config, String> {
    let mut cfg = Config {
        mode: String::new(),
        socket: None,
        agent: None,
        allow_cp: None,
        relay: Relay::Disabled,
        key_path: None,
    };
    let mut it = args.iter();
    while let Some(arg) = it.next() {
        let mut value = |name: &str| {
            it.next()
                .cloned()
                .ok_or_else(|| format!("{name} requires a value"))
        };
        match arg.as_str() {
            "dial" | "serve" if cfg.mode.is_empty() => cfg.mode = arg.clone(),
            "--socket" => cfg.socket = Some(value("--socket")?),
            "--agent" => cfg.agent = Some(value("--agent")?),
            "--allow-cp" => cfg.allow_cp = Some(value("--allow-cp")?),
            "--relay" => cfg.relay = parse_relay(&value("--relay")?)?,
            "--key" => cfg.key_path = Some(value("--key")?),
            other => return Err(format!("unknown argument {other:?}")),
        }
    }
    match cfg.mode.as_str() {
        "dial" => {
            let socket = cfg.socket.as_deref().ok_or("dial mode requires --socket")?;
            if !socket.starts_with('/') {
                return Err("--socket must be an absolute path".into());
            }
        }
        "serve" => {
            if cfg.agent.is_none() {
                return Err("serve mode requires --agent http://127.0.0.1:8420".into());
            }
            match cfg.allow_cp.as_deref() {
                Some(id) if valid_node_id(id) => {}
                _ => {
                    return Err(
                        "serve mode requires --allow-cp <64-hex control-plane iroh id>".into(),
                    )
                }
            }
        }
        _ => return Err("usage: scarlix-iroh-sidecar <dial|serve> [options]".into()),
    }
    Ok(cfg)
}

fn main() -> ExitCode {
    let args: Vec<String> = env::args().skip(1).collect();
    let cfg = match parse_args(&args) {
        Ok(cfg) => cfg,
        Err(e) => {
            eprintln!("scarlix-iroh-sidecar: {e}");
            return ExitCode::from(2);
        }
    };
    eprintln!(
        "scarlix-iroh-sidecar: mode={} relay={:?} alpn={} protocol=v{}",
        cfg.mode,
        cfg.relay,
        String::from_utf8_lossy(ALPN),
        PROTOCOL_VERSION
    );

    #[cfg(feature = "iroh-transport")]
    {
        // TODO(iroh): build the endpoint with the pinned iroh API:
        //   - load/generate the secret key at cfg.key_path (0600),
        //     print the public node id for operator declaration;
        //   - relay/discovery per cfg.relay (Disabled => no relay,
        //     no public discovery; SelfHosted => custom relay map;
        //     Public => defaults);
        //   - dial: UnixListener on cfg.socket (0600), per frame
        //     connect(iroh_node_id, ALPN), one bi stream, forward
        //     the frame, return the response frame; refuse relay
        //     policy mismatch and unknown ops;
        //   - serve: accept loop, refuse peers != cfg.allow_cp,
        //     forward health/inventory to cfg.agent with the
        //     frame's cp_secret as Bearer, return typed JSON.
        eprintln!("scarlix-iroh-sidecar: iroh-transport feature present but transport not implemented yet (slice B skeleton)");
        ExitCode::from(3)
    }
    #[cfg(not(feature = "iroh-transport"))]
    {
        eprintln!(
            "scarlix-iroh-sidecar: built without iroh-transport; refusing to serve (fail-closed skeleton)"
        );
        ExitCode::from(3)
    }
}
