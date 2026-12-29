// Copyright 2026 The OpenCapsula Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//! OpenCapsule plugin SDK for Rust (JSON-RPC 2.0 over stdin/stdout).
//!
//! Supports both speaker (`agent`) and server plugins: tools, events,
//! `host.command`, `host.say`, `host.devices`, `host.request`,
//! `host.instructions`, `plugin.send`, `log`, model providers, speech
//! synthesis/transcription, and HTTP handlers.
//!
//! Do not write to stdout directly; use [`Host::log`] or stderr.

use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};
use std::collections::HashMap;
use std::fmt;
use std::io::{self, BufRead, BufReader, Write};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{mpsc, Arc, Mutex};
use std::thread;

pub const PROTOCOL_VERSION: u32 = 1;

#[derive(Debug, Clone)]
pub struct RpcError {
    pub code: i32,
    pub message: String,
}

impl RpcError {
    pub fn new(message: impl Into<String>) -> Self {
        Self {
            code: -32000,
            message: message.into(),
        }
    }

    pub fn with_code(code: i32, message: impl Into<String>) -> Self {
        Self {
            code,
            message: message.into(),
        }
    }
}

impl fmt::Display for RpcError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "rpc error {}: {}", self.code, self.message)
    }
}

impl std::error::Error for RpcError {}

impl From<io::Error> for RpcError {
    fn from(err: io::Error) -> Self {
        Self::new(err.to_string())
    }
}

impl From<serde_json::Error> for RpcError {
    fn from(err: serde_json::Error) -> Self {
        Self::new(err.to_string())
    }
}

impl From<String> for RpcError {
    fn from(message: String) -> Self {
        Self::new(message)
    }
}

impl From<&str> for RpcError {
    fn from(message: &str) -> Self {
        Self::new(message)
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct Device {
    #[serde(default)]
    pub id: String,
    #[serde(default)]
    pub language: String,
    #[serde(default)]
    pub location: String,
    #[serde(default)]
    pub timezone: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum ParamType {
    String,
    Integer,
    Number,
    Boolean,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Param {
    pub name: String,
    #[serde(rename = "type")]
    pub kind: ParamType,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub description: String,
    #[serde(default, skip_serializing_if = "is_false")]
    pub required: bool,
    #[serde(default, skip_serializing_if = "Vec::is_empty", rename = "enum")]
    pub enum_values: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub minimum: Option<f64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub maximum: Option<f64>,
}

impl Param {
    pub fn new(name: impl Into<String>, kind: ParamType) -> Self {
        Self {
            name: name.into(),
            kind,
            description: String::new(),
            required: false,
            enum_values: Vec::new(),
            minimum: None,
            maximum: None,
        }
    }

    pub fn description(mut self, desc: impl Into<String>) -> Self {
        self.description = desc.into();
        self
    }

    pub fn required(mut self) -> Self {
        self.required = true;
        self
    }

    pub fn enum_values(mut self, values: impl IntoIterator<Item = impl Into<String>>) -> Self {
        self.enum_values = values.into_iter().map(Into::into).collect();
        self
    }

    pub fn range(mut self, min: Option<f64>, max: Option<f64>) -> Self {
        self.minimum = min;
        self.maximum = max;
        self
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ToolSpec {
    pub name: String,
    pub description: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub params: Vec<Param>,
}

impl ToolSpec {
    pub fn new(name: impl Into<String>, description: impl Into<String>) -> Self {
        Self {
            name: name.into(),
            description: description.into(),
            params: Vec::new(),
        }
    }

    pub fn param(mut self, param: Param) -> Self {
        self.params.push(param);
        self
    }
}

#[derive(Debug, Clone, Deserialize)]
pub struct ToolCall {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub args: Map<String, Value>,
    #[serde(default)]
    pub device: Device,
}

#[derive(Debug, Clone, Deserialize)]
pub struct InitInfo {
    #[serde(default)]
    pub protocol: u32,
    #[serde(default)]
    pub host: String,
    #[serde(default)]
    pub host_version: String,
    #[serde(default)]
    pub plugin_dir: String,
    #[serde(default)]
    pub config: Value,
    #[serde(default)]
    pub device: Option<Device>,
}

#[derive(Debug, Clone, Deserialize)]
pub struct Event {
    #[serde(default)]
    pub kind: String,
    #[serde(default)]
    pub device: String,
    #[serde(default)]
    pub data: Value,
}

#[derive(Debug, Clone, Deserialize)]
pub struct PluginMessage {
    #[serde(default)]
    pub device: String,
    #[serde(default)]
    pub data: Value,
}

#[derive(Debug, Clone, Serialize)]
pub struct ProviderSpec {
    pub name: String,
    pub label: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub description: String,
}

#[derive(Debug, Clone, Deserialize)]
pub struct ToolResult {
    #[serde(default)]
    pub id: String,
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub output: Value,
    #[serde(default)]
    pub error: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ToolInvocation {
    pub id: String,
    pub name: String,
    #[serde(default)]
    pub args: Value,
}

#[derive(Debug, Clone, Deserialize)]
pub struct TurnParams {
    #[serde(default)]
    pub provider: String,
    #[serde(default)]
    pub session: String,
    #[serde(default)]
    pub text: String,
    #[serde(default)]
    pub tool_results: Vec<ToolResult>,
    #[serde(default)]
    pub system: String,
    #[serde(default)]
    pub language: String,
    #[serde(default)]
    pub tools: Vec<ToolSpec>,
}

pub struct Turn {
    pub params: TurnParams,
    host: Host,
}

impl Turn {
    pub fn write(&self, text: &str) {
        if !text.is_empty() {
            let _ = self.host.provider_output(&self.params.session, text);
        }
    }
}

#[derive(Debug, Clone, Default, Serialize)]
pub struct TurnReply {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub text: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub tool_calls: Vec<ToolInvocation>,
}

#[derive(Debug, Clone, Serialize)]
pub struct SpeechSpec {
    pub name: String,
    pub label: String,
    #[serde(default, skip_serializing_if = "is_false")]
    pub synthesize: bool,
    #[serde(default, skip_serializing_if = "is_false")]
    pub transcribe: bool,
    #[serde(default, skip_serializing_if = "is_zero")]
    pub sample_rate: u32,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub voices: Vec<String>,
}

#[derive(Debug, Clone)]
pub struct HttpRequest {
    pub method: String,
    pub path: String,
    pub query: String,
    pub headers: HashMap<String, Vec<String>>,
    pub body: Vec<u8>,
    pub remote_addr: String,
}

#[derive(Debug, Clone)]
pub struct HttpResponse {
    pub status: u16,
    pub headers: HashMap<String, Vec<String>>,
    pub body: Vec<u8>,
}

impl HttpResponse {
    pub fn text(status: u16, body: impl Into<String>) -> Self {
        let mut headers = HashMap::new();
        headers.insert(
            "Content-Type".to_string(),
            vec!["text/plain; charset=utf-8".to_string()],
        );
        Self {
            status,
            headers,
            body: body.into().into_bytes(),
        }
    }

    pub fn html(status: u16, body: impl Into<String>) -> Self {
        let mut headers = HashMap::new();
        headers.insert(
            "Content-Type".to_string(),
            vec!["text/html; charset=utf-8".to_string()],
        );
        Self {
            status,
            headers,
            body: body.into().into_bytes(),
        }
    }

    pub fn json(status: u16, value: &Value) -> Self {
        let mut headers = HashMap::new();
        headers.insert(
            "Content-Type".to_string(),
            vec!["application/json".to_string()],
        );
        Self {
            status,
            headers,
            body: serde_json::to_vec(value).unwrap_or_default(),
        }
    }
}

#[derive(Clone)]
pub struct Host {
    inner: Arc<Transport>,
}

struct Transport {
    writer: Mutex<Box<dyn Write + Send>>,
    next_id: AtomicU64,
    pending: Mutex<HashMap<u64, mpsc::Sender<Result<Value, RpcError>>>>,
}

impl Transport {
    fn new(writer: Box<dyn Write + Send>) -> Self {
        Self {
            writer: Mutex::new(writer),
            next_id: AtomicU64::new(1),
            pending: Mutex::new(HashMap::new()),
        }
    }

    fn send_line(&self, value: &Value) -> Result<(), RpcError> {
        let mut line = serde_json::to_string(value)?;
        line.push('\n');
        let mut w = self.writer.lock().map_err(|_| RpcError::new("writer lock poisoned"))?;
        w.write_all(line.as_bytes())?;
        w.flush()?;
        Ok(())
    }

    fn notify(&self, method: &str, params: Value) -> Result<(), RpcError> {
        self.send_line(&json!({
            "jsonrpc": "2.0",
            "method": method,
            "params": params,
        }))
    }

    fn call(&self, method: &str, params: Value) -> Result<Value, RpcError> {
        let id = self.next_id.fetch_add(1, Ordering::Relaxed);
        let (tx, rx) = mpsc::channel();
        {
            let mut p = self.pending.lock().map_err(|_| RpcError::new("pending lock poisoned"))?;
            p.insert(id, tx);
        }
        if let Err(err) = self.send_line(&json!({
            "jsonrpc": "2.0",
            "id": id,
            "method": method,
            "params": params,
        })) {
            if let Ok(mut p) = self.pending.lock() {
                p.remove(&id);
            }
            return Err(err);
        }
        rx.recv()
            .map_err(|_| RpcError::new("host closed connection while waiting for response"))?
    }

    fn resolve(&self, id: u64, res: Result<Value, RpcError>) {
        if let Ok(mut p) = self.pending.lock() {
            if let Some(tx) = p.remove(&id) {
                let _ = tx.send(res);
            }
        }
    }

    fn fail_all(&self, msg: &str) {
        if let Ok(mut p) = self.pending.lock() {
            for (_, tx) in p.drain() {
                let _ = tx.send(Err(RpcError::new(msg)));
            }
        }
    }
}

impl Host {
    pub fn log(&self, level: &str, message: &str) {
        let _ = self
            .inner
            .notify("log", json!({ "level": level, "message": message }));
    }

    pub fn command(&self, device: &str, action: &str, args: Value) -> Result<Value, RpcError> {
        self.inner.call(
            "host.command",
            json!({ "device": device, "action": action, "args": args }),
        )
    }

    pub fn say(&self, device: &str, text: &str, listen: bool) -> Result<String, RpcError> {
        let res = self.inner.call(
            "host.say",
            json!({ "device": device, "text": text, "listen": listen }),
        )?;
        Ok(res
            .get("answer")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_string())
    }

    pub fn devices(&self) -> Result<Vec<Device>, RpcError> {
        let res = self.inner.call("host.devices", json!({}))?;
        let list = res
            .get("devices")
            .cloned()
            .unwrap_or_else(|| Value::Array(Vec::new()));
        Ok(serde_json::from_value(list)?)
    }

    pub fn send(&self, device: &str, data: Value) -> Result<(), RpcError> {
        let _ = self
            .inner
            .call("plugin.send", json!({ "device": device, "data": data }))?;
        Ok(())
    }

    pub fn request(&self, device: &str, text: &str) -> Result<(), RpcError> {
        let _ = self
            .inner
            .call("host.request", json!({ "device": device, "text": text }))?;
        Ok(())
    }

    pub fn set_instructions(&self, text: &str) -> Result<(), RpcError> {
        let _ = self
            .inner
            .call("host.instructions", json!({ "text": text }))?;
        Ok(())
    }

    pub fn provider_output(&self, session: &str, text: &str) -> Result<(), RpcError> {
        self.inner
            .notify("provider.output", json!({ "session": session, "text": text }))
    }

    /// Reports a custom counter increment (exported as `marusya_plugin_<id>_<name>`).
    pub fn metric_inc(&self, name: &str, delta: f64, labels: Value, help: &str) {
        self.report_metric(name, "counter", delta, labels, help, None);
    }

    /// Sets a custom plugin gauge value.
    pub fn metric_set(&self, name: &str, value: f64, labels: Value, help: &str) {
        self.report_metric(name, "gauge", value, labels, help, None);
    }

    /// Observes a sample in a custom plugin histogram.
    pub fn metric_observe(
        &self,
        name: &str,
        value: f64,
        labels: Value,
        help: &str,
        buckets: Option<&[f64]>,
    ) {
        self.report_metric(name, "histogram", value, labels, help, buckets);
    }

    fn report_metric(
        &self,
        name: &str,
        kind: &str,
        value: f64,
        labels: Value,
        help: &str,
        buckets: Option<&[f64]>,
    ) {
        let mut params = Map::new();
        params.insert("name".into(), json!(name));
        params.insert("kind".into(), json!(kind));
        params.insert("value".into(), json!(value));
        if labels.is_object() {
            params.insert("labels".into(), labels);
        }
        if !help.is_empty() {
            params.insert("help".into(), json!(help));
        }
        if let Some(b) = buckets {
            params.insert("buckets".into(), json!(b));
        }
        let _ = self.inner.notify("metrics.report", Value::Object(params));
    }
}

type ToolHandler = Arc<dyn Fn(ToolCall, &Host) -> Result<Value, RpcError> + Send + Sync>;
type InitHandler = Arc<dyn Fn(InitInfo, &Host) -> Result<(), RpcError> + Send + Sync>;
type EventHandler = Arc<dyn Fn(Event, &Host) + Send + Sync>;
type MessageHandler = Arc<dyn Fn(PluginMessage, &Host) + Send + Sync>;
type ShutdownHandler = Arc<dyn Fn(&Host) + Send + Sync>;
type ProviderTurnHandler = Arc<dyn Fn(Turn) -> Result<TurnReply, RpcError> + Send + Sync>;
type ProviderCloseHandler = Arc<dyn Fn(&str, &Host) + Send + Sync>;
type SynthHandler = Arc<dyn Fn(&str, &str, &str, &Host) -> Result<Vec<u8>, RpcError> + Send + Sync>;
type TranscribeHandler = Arc<dyn Fn(&[u8], u32, &str, &Host) -> Result<String, RpcError> + Send + Sync>;
type HttpHandler = Arc<dyn Fn(HttpRequest, &Host) -> Result<HttpResponse, RpcError> + Send + Sync>;

struct ProviderEntry {
    spec: ProviderSpec,
    turn: ProviderTurnHandler,
    close: Option<ProviderCloseHandler>,
}

struct SpeechEntry {
    spec: SpeechSpec,
    synth: Option<SynthHandler>,
    transcribe: Option<TranscribeHandler>,
}

struct HttpEntry {
    public: bool,
    handler: HttpHandler,
}

pub struct Plugin {
    tools: Vec<(ToolSpec, ToolHandler)>,
    events: HashMap<String, Vec<EventHandler>>,
    init: Option<InitHandler>,
    message: Option<MessageHandler>,
    shutdown: Option<ShutdownHandler>,
    instructions: String,
    providers: Vec<ProviderEntry>,
    speech: Vec<SpeechEntry>,
    http: Option<HttpEntry>,
}

impl Default for Plugin {
    fn default() -> Self {
        Self::new()
    }
}

impl Plugin {
    pub fn new() -> Self {
        Self {
            tools: Vec::new(),
            events: HashMap::new(),
            init: None,
            message: None,
            shutdown: None,
            instructions: String::new(),
            providers: Vec::new(),
            speech: Vec::new(),
            http: None,
        }
    }

    pub fn tool<F>(mut self, spec: ToolSpec, handler: F) -> Self
    where
        F: Fn(ToolCall, &Host) -> Result<Value, RpcError> + Send + Sync + 'static,
    {
        self.tools.push((spec, Arc::new(handler)));
        self
    }

    pub fn on_init<F>(mut self, handler: F) -> Self
    where
        F: Fn(InitInfo, &Host) -> Result<(), RpcError> + Send + Sync + 'static,
    {
        self.init = Some(Arc::new(handler));
        self
    }

    pub fn on_event<F>(mut self, kind: impl Into<String>, handler: F) -> Self
    where
        F: Fn(Event, &Host) + Send + Sync + 'static,
    {
        self.events
            .entry(kind.into())
            .or_default()
            .push(Arc::new(handler));
        self
    }

    pub fn on_message<F>(mut self, handler: F) -> Self
    where
        F: Fn(PluginMessage, &Host) + Send + Sync + 'static,
    {
        self.message = Some(Arc::new(handler));
        self
    }

    pub fn on_shutdown<F>(mut self, handler: F) -> Self
    where
        F: Fn(&Host) + Send + Sync + 'static,
    {
        self.shutdown = Some(Arc::new(handler));
        self
    }

    pub fn instructions(mut self, text: impl Into<String>) -> Self {
        self.instructions = text.into();
        self
    }

    pub fn provider<F, C>(mut self, spec: ProviderSpec, turn: F, close: Option<C>) -> Self
    where
        F: Fn(Turn) -> Result<TurnReply, RpcError> + Send + Sync + 'static,
        C: Fn(&str, &Host) + Send + Sync + 'static,
    {
        self.providers.push(ProviderEntry {
            spec,
            turn: Arc::new(turn),
            close: close.map(|c| Arc::new(c) as ProviderCloseHandler),
        });
        self
    }

    pub fn speech<S, T>(mut self, spec: SpeechSpec, synth: Option<S>, transcribe: Option<T>) -> Self
    where
        S: Fn(&str, &str, &str, &Host) -> Result<Vec<u8>, RpcError> + Send + Sync + 'static,
        T: Fn(&[u8], u32, &str, &Host) -> Result<String, RpcError> + Send + Sync + 'static,
    {
        self.speech.push(SpeechEntry {
            spec,
            synth: synth.map(|s| Arc::new(s) as SynthHandler),
            transcribe: transcribe.map(|t| Arc::new(t) as TranscribeHandler),
        });
        self
    }

    pub fn http<F>(mut self, public: bool, handler: F) -> Self
    where
        F: Fn(HttpRequest, &Host) -> Result<HttpResponse, RpcError> + Send + Sync + 'static,
    {
        self.http = Some(HttpEntry {
            public,
            handler: Arc::new(handler),
        });
        self
    }

    pub fn run(self) -> Result<(), RpcError> {
        let stdin = io::stdin();
        let stdout = io::stdout();
        self.run_io(BufReader::new(stdin), Box::new(stdout))
    }

    pub fn run_io<R: BufRead>(self, reader: R, writer: Box<dyn Write + Send>) -> Result<(), RpcError> {
        let transport = Arc::new(Transport::new(writer));
        let host = Host {
            inner: Arc::clone(&transport),
        };
        let state = Arc::new(self);

        for line in reader.lines() {
            let line = line?;
            let trimmed = line.trim();
            if trimmed.is_empty() {
                continue;
            }
            let msg: Value = match serde_json::from_str(trimmed) {
                Ok(v) => v,
                Err(err) => {
                    let _ = transport.send_line(&json!({
                        "jsonrpc": "2.0",
                        "id": Value::Null,
                        "error": { "code": -32700, "message": format!("parse error: {err}") }
                    }));
                    continue;
                }
            };

            // Response to a plugin -> host call.
            if msg.get("method").is_none() {
                if let Some(id) = msg.get("id").and_then(Value::as_u64) {
                    if let Some(err) = msg.get("error") {
                        let code = err.get("code").and_then(Value::as_i64).unwrap_or(-32000) as i32;
                        let message = err
                            .get("message")
                            .and_then(Value::as_str)
                            .unwrap_or("unknown error")
                            .to_string();
                        transport.resolve(id, Err(RpcError::with_code(code, message)));
                    } else {
                        let result = msg.get("result").cloned().unwrap_or(Value::Null);
                        transport.resolve(id, Ok(result));
                    }
                }
                continue;
            }

            let method = msg
                .get("method")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_string();
            let id = msg.get("id").cloned();
            let params = msg.get("params").cloned().unwrap_or(Value::Null);

            if method == "shutdown" {
                if let Some(cb) = &state.shutdown {
                    cb(&host);
                }
                if let Some(req_id) = id {
                    let _ = transport.send_line(&json!({
                        "jsonrpc": "2.0",
                        "id": req_id,
                        "result": {}
                    }));
                }
                break;
            }

            let st = Arc::clone(&state);
            let h = host.clone();
            let tr = Arc::clone(&transport);
            thread::spawn(move || {
                let outcome = st.dispatch(&method, params, &h);
                if let Some(req_id) = id {
                    let reply = match outcome {
                        Ok(result) => json!({
                            "jsonrpc": "2.0",
                            "id": req_id,
                            "result": result,
                        }),
                        Err(err) => json!({
                            "jsonrpc": "2.0",
                            "id": req_id,
                            "error": { "code": err.code, "message": err.message },
                        }),
                    };
                    let _ = tr.send_line(&reply);
                }
            });
        }

        transport.fail_all("stdin closed");
        Ok(())
    }

    fn dispatch(&self, method: &str, params: Value, host: &Host) -> Result<Value, RpcError> {
        match method {
            "initialize" => {
                let info: InitInfo = serde_json::from_value(params)?;
                if let Some(cb) = &self.init {
                    cb(info, host)?;
                }
                let tools: Vec<&ToolSpec> = self.tools.iter().map(|(s, _)| s).collect();
                let mut events: Vec<&String> = self.events.keys().collect();
                events.sort();
                let mut res = Map::new();
                res.insert("protocol".into(), json!(PROTOCOL_VERSION));
                res.insert("tools".into(), serde_json::to_value(tools)?);
                if !events.is_empty() {
                    res.insert("events".into(), serde_json::to_value(events)?);
                }
                if !self.instructions.is_empty() {
                    res.insert("instructions".into(), json!(self.instructions));
                }
                if !self.providers.is_empty() {
                    let specs: Vec<&ProviderSpec> = self.providers.iter().map(|p| &p.spec).collect();
                    res.insert("providers".into(), serde_json::to_value(specs)?);
                }
                if !self.speech.is_empty() {
                    let specs: Vec<&SpeechSpec> = self.speech.iter().map(|s| &s.spec).collect();
                    res.insert("speech".into(), serde_json::to_value(specs)?);
                }
                if let Some(http) = &self.http {
                    res.insert("http".into(), json!({ "public": http.public }));
                }
                Ok(Value::Object(res))
            }
            "tool.call" => {
                let call: ToolCall = serde_json::from_value(params)?;
                for (spec, handler) in &self.tools {
                    if spec.name == call.name {
                        return handler(call, host);
                    }
                }
                Err(RpcError::with_code(-32601, format!("unknown tool {}", call.name)))
            }
            "event" => {
                let ev: Event = serde_json::from_value(params)?;
                if let Some(handlers) = self.events.get(&ev.kind) {
                    for h in handlers {
                        h(ev.clone(), host);
                    }
                }
                if let Some(handlers) = self.events.get("*") {
                    for h in handlers {
                        h(ev.clone(), host);
                    }
                }
                Ok(Value::Null)
            }
            "message" => {
                let m: PluginMessage = serde_json::from_value(params)?;
                if let Some(cb) = &self.message {
                    cb(m, host);
                }
                Ok(Value::Null)
            }
            "provider.turn" => {
                let tp: TurnParams = serde_json::from_value(params)?;
                for entry in &self.providers {
                    if entry.spec.name == tp.provider {
                        let reply = (entry.turn)(Turn {
                            params: tp,
                            host: host.clone(),
                        })?;
                        return Ok(serde_json::to_value(reply)?);
                    }
                }
                Err(RpcError::with_code(
                    -32601,
                    format!("unknown provider {}", tp.provider),
                ))
            }
            "provider.close" => {
                let prov = params.get("provider").and_then(Value::as_str).unwrap_or("");
                let session = params.get("session").and_then(Value::as_str).unwrap_or("");
                for entry in &self.providers {
                    if entry.spec.name == prov {
                        if let Some(close) = &entry.close {
                            close(session, host);
                        }
                        break;
                    }
                }
                Ok(Value::Null)
            }
            "speech.synthesize" => {
                let engine = params.get("engine").and_then(Value::as_str).unwrap_or("");
                let text = params.get("text").and_then(Value::as_str).unwrap_or("");
                let language = params.get("language").and_then(Value::as_str).unwrap_or("");
                let voice = params.get("voice").and_then(Value::as_str).unwrap_or("");
                for entry in &self.speech {
                    if entry.spec.name == engine {
                        if let Some(synth) = &entry.synth {
                            let pcm = synth(text, language, voice, host)?;
                            return Ok(json!({ "audio": base64_encode(&pcm) }));
                        }
                    }
                }
                Err(RpcError::with_code(
                    -32601,
                    format!("unknown speech synthesizer {engine}"),
                ))
            }
            "speech.transcribe" => {
                let engine = params.get("engine").and_then(Value::as_str).unwrap_or("");
                let audio_b64 = params.get("audio").and_then(Value::as_str).unwrap_or("");
                let sample_rate = params
                    .get("sample_rate")
                    .and_then(Value::as_u64)
                    .unwrap_or(16000) as u32;
                let language = params.get("language").and_then(Value::as_str).unwrap_or("");
                let pcm = base64_decode(audio_b64)?;
                for entry in &self.speech {
                    if entry.spec.name == engine {
                        if let Some(transcribe) = &entry.transcribe {
                            let text = transcribe(&pcm, sample_rate, language, host)?;
                            return Ok(json!({ "text": text }));
                        }
                    }
                }
                Err(RpcError::with_code(
                    -32601,
                    format!("unknown speech transcriber {engine}"),
                ))
            }
            "http.request" => {
                let entry = self
                    .http
                    .as_ref()
                    .ok_or_else(|| RpcError::with_code(-32601, "http handler not registered"))?;
                let req = HttpRequest {
                    method: params
                        .get("method")
                        .and_then(Value::as_str)
                        .unwrap_or("GET")
                        .to_string(),
                    path: params
                        .get("path")
                        .and_then(Value::as_str)
                        .unwrap_or("/")
                        .to_string(),
                    query: params
                        .get("query")
                        .and_then(Value::as_str)
                        .unwrap_or_default()
                        .to_string(),
                    headers: params
                        .get("header")
                        .cloned()
                        .and_then(|v| serde_json::from_value(v).ok())
                        .unwrap_or_default(),
                    body: base64_decode(
                        params.get("body").and_then(Value::as_str).unwrap_or_default(),
                    )?,
                    remote_addr: params
                        .get("remote_addr")
                        .and_then(Value::as_str)
                        .unwrap_or_default()
                        .to_string(),
                };
                let resp = (entry.handler)(req, host)?;
                Ok(json!({
                    "status": resp.status,
                    "header": resp.headers,
                    "body": base64_encode(&resp.body),
                }))
            }
            _ => Err(RpcError::with_code(-32601, format!("method not found: {method}"))),
        }
    }
}

fn is_false(v: &bool) -> bool {
    !*v
}

fn is_zero(v: &u32) -> bool {
    *v == 0
}

const B64_TABLE: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";

fn base64_encode(input: &[u8]) -> String {
    let mut out = String::with_capacity(input.len().div_ceil(3) * 4);
    for chunk in input.chunks(3) {
        let b0 = chunk[0] as u32;
        let b1 = if chunk.len() > 1 { chunk[1] as u32 } else { 0 };
        let b2 = if chunk.len() > 2 { chunk[2] as u32 } else { 0 };
        let n = (b0 << 16) | (b1 << 8) | b2;
        out.push(B64_TABLE[((n >> 18) & 0x3f) as usize] as char);
        out.push(B64_TABLE[((n >> 12) & 0x3f) as usize] as char);
        if chunk.len() > 1 {
            out.push(B64_TABLE[((n >> 6) & 0x3f) as usize] as char);
        } else {
            out.push('=');
        }
        if chunk.len() > 2 {
            out.push(B64_TABLE[(n & 0x3f) as usize] as char);
        } else {
            out.push('=');
        }
    }
    out
}

fn base64_decode(input: &str) -> Result<Vec<u8>, RpcError> {
    let mut out = Vec::with_capacity(input.len() * 3 / 4);
    let mut buf: u32 = 0;
    let mut bits: u8 = 0;
    for b in input.bytes() {
        let val = match b {
            b'A'..=b'Z' => b - b'A',
            b'a'..=b'z' => b - b'a' + 26,
            b'0'..=b'9' => b - b'0' + 52,
            b'+' => 62,
            b'/' => 63,
            b'=' | b'\r' | b'\n' | b' ' | b'\t' => continue,
            _ => return Err(RpcError::new("invalid base64 character")),
        };
        buf = (buf << 6) | (val as u32);
        bits += 6;
        if bits >= 8 {
            bits -= 8;
            out.push(((buf >> bits) & 0xff) as u8);
        }
    }
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Cursor;

    struct SharedWriter(Arc<Mutex<Vec<u8>>>);
    impl Write for SharedWriter {
        fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
            self.0.lock().unwrap().write(buf)
        }
        fn flush(&mut self) -> io::Result<()> {
            Ok(())
        }
    }

    #[test]
    fn base64_roundtrip() {
        for sample in [&b""[..], b"a", b"ab", b"abc", b"hello OpenCapsule!"] {
            let enc = base64_encode(sample);
            let dec = base64_decode(&enc).unwrap();
            assert_eq!(dec, sample);
        }
    }

    #[test]
    fn initialize_and_tool_call() {
        let input = concat!(
            r#"{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocol":1,"host":"server"}}"#,
            "\n",
            r#"{"jsonrpc":"2.0","id":2,"method":"tool.call","params":{"name":"ping","args":{"msg":"hi"},"device":{"id":"k1"}}}"#,
            "\n",
            r#"{"jsonrpc":"2.0","id":3,"method":"shutdown","params":{}}"#,
            "\n"
        );
        let out_buf = Arc::new(Mutex::new(Vec::new()));
        let plugin = Plugin::new().tool(
            ToolSpec::new("ping", "Returns pong.").param(Param::new("msg", ParamType::String)),
            |call, _| {
                let msg = call
                    .args
                    .get("msg")
                    .and_then(Value::as_str)
                    .unwrap_or_default();
                Ok(json!({ "reply": format!("pong:{msg}"), "device": call.device.id }))
            },
        );
        plugin
            .run_io(Cursor::new(input), Box::new(SharedWriter(Arc::clone(&out_buf))))
            .unwrap();

        // Give worker threads a moment to flush responses before shutdown exits.
        thread::sleep(std::time::Duration::from_millis(50));
        let raw = String::from_utf8(out_buf.lock().unwrap().clone()).unwrap();
        let replies: Vec<Value> = raw
            .lines()
            .map(|l| serde_json::from_str(l).unwrap())
            .collect();
        assert!(replies.iter().any(|r| r["id"] == 1 && r["result"]["protocol"] == 1));
        assert!(replies
            .iter()
            .any(|r| r["id"] == 2 && r["result"]["reply"] == "pong:hi"));
        assert!(replies.iter().any(|r| r["id"] == 3));
    }
}
