//! Runs the mobile Tor on this computer, to try it without a phone:
//!
//!   cargo run --release --example socks -- <state dir> <cache dir>
//!
//! It prints the SOCKS5 address once Tor is ready and runs until stopped.
use std::ffi::CString;
use std::time::Duration;

fn main() {
    let args: Vec<String> = std::env::args().collect();
    assert!(args.len() == 3, "usage: socks <state dir> <cache dir>");
    let state = CString::new(args[1].as_str()).unwrap();
    let cache = CString::new(args[2].as_str()).unwrap();
    assert_eq!(unsafe { al_native::tor::al_arti_start(state.as_ptr(), cache.as_ptr()) }, 0);
    let mut last = 255;
    loop {
        let (mut port, mut pct) = (0u16, 0u8);
        let state = unsafe { al_native::tor::al_arti_status(&mut port, &mut pct) };
        if pct != last {
            eprintln!("progress {pct}%");
            last = pct;
        }
        match state {
            2 => {
                println!("127.0.0.1:{port}");
                break;
            }
            3 => panic!("tor failed to start"),
            _ => std::thread::sleep(Duration::from_millis(250)),
        }
    }
    loop {
        std::thread::sleep(Duration::from_secs(3600));
    }
}
