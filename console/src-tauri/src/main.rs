// tether 值守端：本机值守窗口。只运行本机 `tether` 的一组固定子命令，不开端口。
#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

use std::io::Write;
use std::process::{Command, Stdio};

use serde::Serialize;

#[derive(Serialize)]
struct CmdOut {
	code: i32,
	stdout: String,
	stderr: String,
}

// tether_bin finds the tether program to run. A Finder-launched app does not
// inherit the shell PATH, so prefer a tether bundled next to this executable
// (inside the .app), then well-known install locations, then $TETHER_BIN.
fn tether_bin() -> String {
	if let Ok(v) = std::env::var("TETHER_BIN") {
		if !v.is_empty() {
			return v;
		}
	}
	if let Ok(exe) = std::env::current_exe() {
		if let Some(dir) = exe.parent() {
			let side = dir.join(if cfg!(windows) { "tether.exe" } else { "tether" });
			if side.is_file() {
				return side.to_string_lossy().into_owned();
			}
		}
	}
	if let Ok(home) = std::env::var("HOME") {
		let p = std::path::Path::new(&home).join(".local/bin/tether");
		if p.is_file() {
			return p.to_string_lossy().into_owned();
		}
	}
	for p in ["/opt/homebrew/bin/tether", "/usr/local/bin/tether", "/usr/bin/tether"] {
		if std::path::Path::new(p).is_file() {
			return p.to_string();
		}
	}
	"tether".into()
}

// allowed restricts the console to the local commands its pages need.
// Nothing here reaches another computer: devices, pairing and Kiro account
// switching are local-only in tether and refuse --node/--relay themselves.
fn allowed(args: &[String]) -> bool {
	if args.iter().any(|a| a == "--node" || a == "--relay" || a == "--node-id") {
		return false;
	}
	match args.first().map(String::as_str) {
		Some("kiro") => args.get(1).map(String::as_str) == Some("account"),
		Some("pair") | Some("devices") | Some("capabilities") => true,
		_ => false,
	}
}

fn run_blocking(args: Vec<String>, stdin_text: Option<String>) -> Result<CmdOut, String> {
	let mut child = Command::new(tether_bin())
		.args(&args)
		.stdin(Stdio::piped())
		.stdout(Stdio::piped())
		.stderr(Stdio::piped())
		.spawn()
		.map_err(|e| format!("找不到 tether：{e}"))?;
	{
		let mut stdin = child.stdin.take().ok_or("no stdin")?;
		if let Some(text) = stdin_text {
			stdin.write_all(text.as_bytes()).map_err(|e| e.to_string())?;
		}
		// stdin closes here
	}
	let out = child.wait_with_output().map_err(|e| e.to_string())?;
	Ok(CmdOut {
		code: out.status.code().unwrap_or(-1),
		stdout: String::from_utf8_lossy(&out.stdout).to_string(),
		stderr: String::from_utf8_lossy(&out.stderr).to_string(),
	})
}

// run_tether runs one allowed tether command off the UI thread, so a
// refresh that waits on the network does not freeze the window. Account
// credentials arrive on stdin, never as arguments.
#[tauri::command]
async fn run_tether(args: Vec<String>, stdin_text: Option<String>) -> Result<CmdOut, String> {
	if !allowed(&args) {
		return Err("command not allowed".into());
	}
	tauri::async_runtime::spawn_blocking(move || run_blocking(args, stdin_text))
		.await
		.map_err(|e| e.to_string())?
}

// qr_svg renders a pairing link as an SVG QR code, locally: the link never
// leaves this computer to be drawn.
#[tauri::command]
fn qr_svg(text: String) -> Result<String, String> {
	if text.is_empty() || text.len() > 2048 {
		return Err("bad link".into());
	}
	let code = qrcode::QrCode::with_error_correction_level(text.as_bytes(), qrcode::EcLevel::M)
		.map_err(|e| e.to_string())?;
	Ok(code
		.render::<qrcode::render::svg::Color>()
		.quiet_zone(true)
		.min_dimensions(240, 240)
		.dark_color(qrcode::render::svg::Color("#171716"))
		.light_color(qrcode::render::svg::Color("#fffefa"))
		.build())
}

fn main() {
	tauri::Builder::default()
		.invoke_handler(tauri::generate_handler![run_tether, qr_svg])
		.run(tauri::generate_context!())
		.expect("tether 值守端启动失败");
}
