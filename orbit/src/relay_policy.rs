//! Where the relay agrees to connect. The edge decides, never the hub.

use std::net::{IpAddr, Ipv4Addr};

/// What the relay connects to: YouTube, and only that.
const HOSTS: &[&str] = &[
    "youtube.com",
    "youtube-nocookie.com",
    "youtu.be",
    "googlevideo.com",
    "ytimg.com",
    "ggpht.com",
    "googleapis.com",
];

/// Where the relay agrees to connect. The edge decides, never the hub.
#[derive(Clone, Copy)]
pub struct Policy {
    pub allowed: fn(host: &str, port: u16) -> bool,
    /// Refuse names that resolve to private addresses.
    pub public_only: bool,
}

impl Policy {
    pub const YOUTUBE: Policy = Policy {
        allowed: youtube,
        public_only: true,
    };
}

/// Port 443 of a YouTube host name (not an address).
pub fn youtube(host: &str, port: u16) -> bool {
    port == 443
        && host.parse::<IpAddr>().is_err()
        && host.bytes().all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'.' || b == b'-')
        && HOSTS.iter().any(|d| host == *d || host.strip_suffix(d).is_some_and(|p| p.ends_with('.')))
}

/// An address on the internet: not private, loopback, link-local, CGNAT,
/// multicast, reserved or documentation.
pub fn public(ip: IpAddr) -> bool {
    match ip {
        IpAddr::V4(a) => {
            let o = a.octets();
            !(a.is_private()
                || a.is_loopback()
                || a.is_link_local()
                || a.is_unspecified()
                || a.is_broadcast()
                || a.is_multicast()
                || a.is_documentation()
                || o[0] == 0
                || (o[0] == 100 && o[1] & 0xc0 == 64) // CGNAT, Tailscale
                || (o[0] == 198 && o[1] & 0xfe == 18) // benchmarking
                || (o[0] == 192 && o[1] == 0 && o[2] == 0)
                || o[0] >= 240)
        }
        IpAddr::V6(a) => {
            let s = a.segments();
            let v4 = |hi: u16, lo: u16| IpAddr::V4(Ipv4Addr::from((u32::from(hi) << 16) | u32::from(lo)));
            if let Some(mapped) = a.to_ipv4_mapped() {
                return public(IpAddr::V4(mapped));
            }
            if s[0] == 0x64 && s[1] == 0xff9b && s[2..6] == [0; 4] {
                return public(v4(s[6], s[7])); // NAT64
            }
            if s[0] == 0x2002 {
                return public(v4(s[1], s[2])); // 6to4
            }
            !(s[..6] == [0; 6] // unspecified, loopback, IPv4-compatible
                || a.is_multicast()
                || s[0] & 0xfe00 == 0xfc00 // unique local
                || s[0] & 0xffc0 == 0xfe80 // link-local
                || s[0] & 0xffc0 == 0xfec0 // site-local
                || (s[0] == 0x2001 && s[1] == 0xdb8))
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn connects_only_to_youtube() {
        for ok in ["www.youtube.com", "youtube.com", "rr3---sn-x.googlevideo.com", "i.ytimg.com", "youtu.be"] {
            assert!(youtube(ok, 443), "{ok}");
        }
        assert!(!youtube("www.youtube.com", 80));
        for bad in [
            "evilyoutube.com",
            "youtube.com.evil.net",
            "142.250.1.1",
            "::1",
            "router.local",
            "a\0.youtube.com",
            "WWW.YOUTUBE.COM", // lowered before the check
            "",
        ] {
            assert!(!youtube(bad, 443), "{bad}");
        }
    }

    #[test]
    fn knows_public_addresses() {
        for ok in ["142.250.183.14", "8.8.8.8", "2404:6800:4009:82b::200e", "64:ff9b::808:808"] {
            assert!(public(ok.parse().unwrap()), "{ok}");
        }
        for bad in [
            "127.0.0.1", "10.1.2.3", "172.20.0.1", "192.168.1.10", "169.254.1.1", "100.120.51.12",
            "0.0.0.0", "255.255.255.255", "224.0.0.1", "::1", "::", "fd7a:115c:a1e0::1", "fe80::1",
            "::ffff:192.168.1.1", "64:ff9b::c0a8:101", "2002:c0a8:101::1", "2001:db8::1",
        ] {
            assert!(!public(bad.parse().unwrap()), "{bad}");
        }
    }
}
