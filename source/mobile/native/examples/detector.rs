//! Runs the mobile privacy detector on this computer, to test it without a phone:
//!
//!   cargo run --release --example detector -- <model dir> <64 hex key>
//!
//! It prints the port once the model is loaded and runs until stopped.
use std::ffi::CString;
use std::time::Duration;

fn main() {
    let args: Vec<String> = std::env::args().collect();
    assert!(args.len() == 3, "usage: detector <model dir> <key>");
    let dir = CString::new(args[1].as_str()).unwrap();
    let key = CString::new(args[2].as_str()).unwrap();
    assert_eq!(unsafe { al_native::detector::al_detector_start(dir.as_ptr(), key.as_ptr()) }, 0);
    loop {
        let mut port = 0u16;
        match unsafe { al_native::detector::al_detector_status(&mut port) } {
            2 => {
                println!("{port}");
                break;
            }
            3 => panic!("the detector failed to load"),
            _ => std::thread::sleep(Duration::from_millis(200)),
        }
    }
    loop {
        std::thread::sleep(Duration::from_secs(3600));
    }
}
