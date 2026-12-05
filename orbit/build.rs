// Links libopus. OPUS_LIB_DIR points at a static libopus.a (the Pi build);
// without it, the system's shared libopus is used.
fn main() {
    println!("cargo:rerun-if-env-changed=OPUS_LIB_DIR");
    match std::env::var("OPUS_LIB_DIR") {
        Ok(dir) => {
            println!("cargo:rustc-link-search=native={dir}");
            println!("cargo:rustc-link-lib=static=opus");
        }
        Err(_) => println!("cargo:rustc-link-lib=opus"),
    }
}
