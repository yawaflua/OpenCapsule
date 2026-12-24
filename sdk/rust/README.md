# OpenCapsule Plugin SDK (Rust)

Крейт `marusya-plugin-sdk` реализует протокол плагинов (JSON-RPC 2.0 по `stdin`/`stdout`, см. [sdk/README.md](../README.md)) для серверных и колоночных плагинов.

## Подключение

В `Cargo.toml` вашего плагина:

```toml
[dependencies]
marusya-plugin-sdk = { path = "../../sdk/rust" }
serde_json = "1"
```

## Пример

```rust
use marusya_plugin_sdk::{Param, ParamType, Plugin, ToolSpec};
use serde_json::json;

fn main() {
    let plugin = Plugin::new().tool(
        ToolSpec::new("roll_dice", "Rolls dice and returns the values.")
            .param(Param::new("count", ParamType::Integer).range(Some(1.0), Some(10.0))),
        |call, host| {
            let count = call.args.get("count").and_then(|v| v.as_u64()).unwrap_or(1);
            let _ = host.command(&call.device.id, "ring.set", json!({ "scene": "rainbow" }));
            Ok(json!({ "count": count, "values": [4] }))
        },
    );

    if let Err(err) = plugin.run() {
        eprintln!("plugin error: {err}");
        std::process::exit(1);
    }
}
```

## Сборка для колонки (`linux/arm64`)

```bash
rustup target add aarch64-unknown-linux-musl
cargo build --release --target aarch64-unknown-linux-musl
```
