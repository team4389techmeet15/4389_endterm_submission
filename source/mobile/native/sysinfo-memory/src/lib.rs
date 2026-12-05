//! The part of the sysinfo crate that Arti uses, for Apple platforms and Linux.
//!
//! Arti's memory quota (tor-memquota) asks sysinfo for the total RAM and nothing else. sysinfo
//! 0.38 does not build for iOS: it calls proc_pidinfo, which libc offers only on macOS and
//! which App Store review refuses. This crate answers the same calls with
//! sysctl("hw.memsize"), which iOS allows. mobile/native/Cargo.toml puts it in place of sysinfo
//! with [patch.crates-io].

#[cfg(not(any(target_os = "ios", target_os = "macos", target_os = "linux")))]
compile_error!("this sysinfo stand-in is for Apple platforms and Linux only");

/// What to refresh. Only RAM exists here.
#[derive(Clone, Copy, Debug, Default)]
pub struct MemoryRefreshKind {
    ram: bool,
}

impl MemoryRefreshKind {
    pub fn nothing() -> Self {
        Self { ram: false }
    }

    pub fn with_ram(mut self) -> Self {
        self.ram = true;
        self
    }
}

/// Cgroup limits. Apple platforms have none.
#[derive(Clone, Copy, Debug, Default)]
pub struct CGroupLimits {
    pub total_memory: u64,
    pub free_memory: u64,
    pub free_swap: u64,
    pub rss: u64,
}

#[derive(Debug, Default)]
pub struct System {
    total_memory: u64,
}

impl System {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn refresh_memory_specifics(&mut self, kind: MemoryRefreshKind) {
        if kind.ram {
            self.total_memory = memsize().unwrap_or(0);
        }
    }

    /// Total RAM in bytes, 0 when unknown.
    pub fn total_memory(&self) -> u64 {
        self.total_memory
    }

    pub fn cgroup_limits(&self) -> Option<CGroupLimits> {
        None
    }
}

/// The total RAM on Linux, where the GitHub workflow builds the crate to test the detector.
#[cfg(target_os = "linux")]
fn memsize() -> Option<u64> {
    let pages = unsafe { libc::sysconf(libc::_SC_PHYS_PAGES) };
    let size = unsafe { libc::sysconf(libc::_SC_PAGESIZE) };
    (pages > 0 && size > 0).then(|| pages as u64 * size as u64)
}

#[cfg(any(target_os = "ios", target_os = "macos"))]
fn memsize() -> Option<u64> {
    let mut value: u64 = 0;
    let mut len = std::mem::size_of::<u64>();
    let rc = unsafe {
        libc::sysctlbyname(
            c"hw.memsize".as_ptr(),
            (&mut value as *mut u64).cast(),
            &mut len,
            std::ptr::null_mut(),
            0,
        )
    };
    (rc == 0 && len == std::mem::size_of::<u64>() && value > 0).then_some(value)
}

#[cfg(test)]
mod tests {
    #[test]
    fn reads_the_ram() {
        let mut s = super::System::new();
        s.refresh_memory_specifics(super::MemoryRefreshKind::nothing().with_ram());
        assert!(s.total_memory() > 1 << 30);
        assert!(s.cgroup_limits().is_none());
    }
}
