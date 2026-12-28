// Copyright 2026 The Marusya-Gemini Authors.
// SPDX-License-Identifier: GPL-3.0-or-later

//! Offline speech recognition (STT) server plugin for OpenCapsule backed by
//! Telegram's TinyASR (`tinyasr`).
//!
//! Declares a single speech engine (`tinyasr`) with `transcribe: true`. The
//! host sends 16-bit little-endian mono PCM over JSON-RPC (`speech.transcribe`)
//! and receives the recognized text. Models are loaded lazily on first use (and
//! warmed up in the background on startup when present) so `initialize` never
//! blocks and subsequent utterances reuse the in-memory INT4 weights.

use std::collections::HashMap;
use std::io::Read;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex, RwLock};

use flate2::read::GzDecoder;
use marusya_plugin_sdk::{Host, InitInfo, Plugin, RpcError, SpeechSpec};
use serde_json::Value;
use tinyasr::{DEFAULT_BEAM, Files, Models, SAMPLE_RATE, Transcription, Word};

const ENGINE_NAME: &str = "tinyasr";
const ENGINE_LABEL: &str = "TinyASR (офлайн)";
const DEFAULT_MODEL: &str = "models/en-ru-uk.tzf.gz";
const DEFAULT_VAD: &str = "models/silero_vad.onnx.gz";
const DEFAULT_LANG: &str = "ru";

#[derive(Debug, Clone)]
struct Config {
    model: PathBuf,
    models: HashMap<String, PathBuf>,
    vad: PathBuf,
    default_language: String,
    beam: usize,
    threads: usize,
}

impl Default for Config {
    fn default() -> Self {
        Self {
            model: PathBuf::from(DEFAULT_MODEL),
            models: HashMap::new(),
            vad: PathBuf::from(DEFAULT_VAD),
            default_language: DEFAULT_LANG.to_string(),
            beam: DEFAULT_BEAM,
            threads: auto_threads(),
        }
    }
}

impl Config {
    fn from_init(info: &InitInfo) -> Self {
        let base = if !info.plugin_dir.is_empty() {
            PathBuf::from(&info.plugin_dir)
        } else if let Ok(dir) = std::env::var("MARUSYA_PLUGIN_DIR") {
            PathBuf::from(dir)
        } else {
            PathBuf::from(".")
        };

        let cfg = info.config.as_object();
        let str_opt = |key: &str| -> Option<String> {
            cfg.and_then(|m| m.get(key))
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(ToOwned::to_owned)
        };

        let model = resolve_path(
            &base,
            &str_opt("model").unwrap_or_else(|| DEFAULT_MODEL.into()),
        );
        let vad = resolve_path(&base, &str_opt("vad").unwrap_or_else(|| DEFAULT_VAD.into()));
        let default_language = str_opt("default_language").unwrap_or_else(|| DEFAULT_LANG.into());

        let mut models = HashMap::new();
        if let Some(map) = cfg.and_then(|m| m.get("models")).and_then(Value::as_object) {
            for (lang, val) in map {
                if let Some(p) = val.as_str().map(str::trim).filter(|s| !s.is_empty()) {
                    models.insert(lang.trim().to_ascii_lowercase(), resolve_path(&base, p));
                }
            }
        }

        let beam = cfg
            .and_then(|m| m.get("beam"))
            .and_then(Value::as_u64)
            .map(|v| (v as usize).clamp(1, 16))
            .unwrap_or(DEFAULT_BEAM);

        let threads = cfg
            .and_then(|m| m.get("threads"))
            .and_then(Value::as_u64)
            .map(|v| v as usize)
            .filter(|&v| v > 0)
            .unwrap_or_else(auto_threads);

        Self {
            model,
            models,
            vad,
            default_language,
            beam,
            threads,
        }
    }

    /// Selects the model file for a requested BCP-47 language tag, checking
    /// `models` for an exact or primary-subtag match before falling back to
    /// `model`.
    fn model_path_for(&self, requested_lang: &str) -> &Path {
        for cand in lang_candidates(requested_lang) {
            if let Some(p) = self.models.get(&cand) {
                return p.as_path();
            }
        }
        self.model.as_path()
    }
}

fn auto_threads() -> usize {
    std::thread::available_parallelism()
        .map(|n| n.get().clamp(1, 4))
        .unwrap_or(1)
}

fn resolve_path(base: &Path, raw: &str) -> PathBuf {
    let p = Path::new(raw);
    if p.is_absolute() {
        p.to_path_buf()
    } else {
        base.join(p)
    }
}

/// Holds configuration and lazily loaded TinyASR model packs.
struct Engine {
    cfg: RwLock<Config>,
    load_lock: Mutex<()>,
    vad_bytes: RwLock<Option<Vec<u8>>>,
    loaded: RwLock<HashMap<PathBuf, Arc<Models>>>,
}

impl Engine {
    fn new() -> Self {
        Self {
            cfg: RwLock::new(Config::default()),
            load_lock: Mutex::new(()),
            vad_bytes: RwLock::new(None),
            loaded: RwLock::new(HashMap::new()),
        }
    }

    fn configure(&self, info: &InitInfo, host: &Host) {
        let cfg = Config::from_init(info);
        let default_model = cfg.model.clone();
        let vad_path = cfg.vad.clone();

        *self.cfg.write().unwrap() = cfg;
        *self.vad_bytes.write().unwrap() = None;
        self.loaded.write().unwrap().clear();

        if !default_model.is_file() || !vad_path.is_file() {
            host.log(
                "warn",
                &format!(
                    "tinyasr: файлы модели не найдены (model={}, vad={}); скачайте их скриптом download-models.sh или укажите пути в config",
                    default_model.display(),
                    vad_path.display()
                ),
            );
            return;
        }

        host.log(
            "info",
            &format!(
                "tinyasr: модель {} готова к фоновой загрузке",
                default_model.display()
            ),
        );
    }

    /// Warms up the default model pack in the background so the first spoken
    /// turn has no cold-start delay.
    fn warm_up(self: &Arc<Self>, host: Host) {
        let cfg = self.cfg.read().unwrap().clone();
        if !cfg.model.is_file() || !cfg.vad.is_file() {
            return;
        }
        let engine = Arc::clone(self);
        std::thread::spawn(
            move || match engine.get_or_load(&cfg.model, &cfg.vad, cfg.threads) {
                Ok(m) => host.log(
                    "info",
                    &format!(
                        "tinyasr: модель загружена ({}, языки: {}, потоков: {})",
                        cfg.model.display(),
                        m.langs().join(", "),
                        cfg.threads
                    ),
                ),
                Err(err) => host.log("error", &format!("tinyasr: ошибка прогрева модели: {err}")),
            },
        );
    }

    fn get_or_load(
        &self,
        model_path: &Path,
        vad_path: &Path,
        threads: usize,
    ) -> Result<Arc<Models>, String> {
        if let Some(m) = self.loaded.read().unwrap().get(model_path) {
            return Ok(Arc::clone(m));
        }

        // Serialize loading so concurrent calls do not decode the same model twice.
        let _guard = self.load_lock.lock().unwrap();
        if let Some(m) = self.loaded.read().unwrap().get(model_path) {
            return Ok(Arc::clone(m));
        }

        let vad = self.load_vad_bytes(vad_path)?;
        let asr = read_maybe_gzip(model_path, "модель ASR")?;
        let mut models = Models::load(Files {
            asr: &asr,
            vad: &vad,
        })
        .map_err(|e| format!("не удалось загрузить модель {}: {e}", model_path.display()))?;
        models.set_threads(threads);

        let arc = Arc::new(models);
        self.loaded
            .write()
            .unwrap()
            .insert(model_path.to_path_buf(), Arc::clone(&arc));
        Ok(arc)
    }

    fn load_vad_bytes(&self, vad_path: &Path) -> Result<Vec<u8>, String> {
        if let Some(bytes) = self.vad_bytes.read().unwrap().as_ref() {
            return Ok(bytes.clone());
        }
        let bytes = read_maybe_gzip(vad_path, "модель Silero VAD")?;
        *self.vad_bytes.write().unwrap() = Some(bytes.clone());
        Ok(bytes)
    }

    fn transcribe(&self, pcm: &[u8], sample_rate: u32, language: &str) -> Result<String, RpcError> {
        if pcm.len() < 2 {
            return Ok(String::new());
        }

        let cfg = self.cfg.read().unwrap().clone();
        let model_path = cfg.model_path_for(language).to_path_buf();
        let models = self
            .get_or_load(&model_path, &cfg.vad, cfg.threads)
            .map_err(RpcError::new)?;

        let samples = pcm_s16le_to_f32(pcm);
        let rate = if sample_rate == 0 {
            SAMPLE_RATE
        } else {
            sample_rate
        };
        let audio_16k = resample_linear(&samples, rate, SAMPLE_RATE);

        let available = models.langs();
        let picked = pick_languages(&available, language, &cfg.default_language);

        let mut words = Vec::new();
        for piece in Transcription::new(&models, &audio_16k, &picked, cfg.beam) {
            words.extend(piece);
        }
        Ok(format_words(&words))
    }
}

/// Reads a file from disk and transparently gunzips it if it starts with the
/// gzip magic bytes (`1f 8b`).
fn read_maybe_gzip(path: &Path, label: &str) -> Result<Vec<u8>, String> {
    let raw = std::fs::read(path)
        .map_err(|e| format!("не удалось прочитать {label} ({}): {e}", path.display()))?;
    maybe_gunzip(&raw)
        .map_err(|e| format!("не удалось распаковать {label} ({}): {e}", path.display()))
}

fn maybe_gunzip(raw: &[u8]) -> Result<Vec<u8>, String> {
    if raw.len() >= 2 && raw[0] == 0x1f && raw[1] == 0x8b {
        let mut decoder = GzDecoder::new(raw);
        let mut out = Vec::new();
        decoder.read_to_end(&mut out).map_err(|e| e.to_string())?;
        Ok(out)
    } else {
        Ok(raw.to_vec())
    }
}

/// Converts signed 16-bit little-endian mono PCM into normalized `[-1.0, 1.0]`
/// f32 samples expected by TinyASR.
fn pcm_s16le_to_f32(pcm: &[u8]) -> Vec<f32> {
    let (chunks, _) = pcm.as_chunks::<2>();
    let mut out = Vec::with_capacity(chunks.len());
    for &chunk in chunks {
        let s = i16::from_le_bytes(chunk);
        out.push(f32::from(s) / 32768.0);
    }
    out
}

/// Linear resampler for mono f32 audio. Avoids external DSP dependencies while
/// staying accurate enough for 24/48 kHz -> 16 kHz speech downsampling.
fn resample_linear(samples: &[f32], src_rate: u32, dst_rate: u32) -> Vec<f32> {
    if samples.is_empty() || src_rate == 0 || dst_rate == 0 || src_rate == dst_rate {
        return samples.to_vec();
    }
    let out_len = ((samples.len() as u64) * (dst_rate as u64) / (src_rate as u64)) as usize;
    if out_len == 0 {
        return Vec::new();
    }
    let ratio = src_rate as f64 / dst_rate as f64;
    let last = samples.len() - 1;
    let mut out = Vec::with_capacity(out_len);
    for i in 0..out_len {
        let pos = i as f64 * ratio;
        let idx = (pos as usize).min(last);
        let next = (idx + 1).min(last);
        let frac = (pos - idx as f64) as f32;
        out.push(samples[idx] + (samples[next] - samples[idx]) * frac);
    }
    out
}

/// Produces normalized candidate codes for a BCP-47 tag (e.g. `"ru-RU"` ->
/// `["ru-ru", "ru_ru", "ru"]`).
fn lang_candidates(tag: &str) -> Vec<String> {
    let trimmed = tag.trim().to_ascii_lowercase();
    if trimmed.is_empty() {
        return Vec::new();
    }
    let mut out = Vec::new();
    let dash = trimmed.replace('_', "-");
    let under = trimmed.replace('-', "_");
    out.push(dash.clone());
    if under != dash {
        out.push(under);
    }
    if let Some((primary, _)) = dash.split_once('-')
        && !primary.is_empty()
        && !out.iter().any(|c| c == primary)
    {
        out.push(primary.to_string());
    }
    out
}

/// Picks the language code(s) to pass to TinyASR from the loaded model's
/// advertised codes, preferring the request hint, then the configured default,
/// then the model's first language.
fn pick_languages<'a>(available: &[&'a str], requested: &str, default_lang: &str) -> Vec<&'a str> {
    for tag in [requested, default_lang] {
        for cand in lang_candidates(tag) {
            if let Some(&matched) = available
                .iter()
                .find(|&&code| code.eq_ignore_ascii_case(&cand))
            {
                return vec![matched];
            }
        }
    }
    available.first().copied().into_iter().collect()
}

/// Joins recognized words into a single utterance string, honoring `word.join`
/// (which marks sub-word units such as Chinese characters or Khmer syllables
/// that must not be preceded by a space).
fn format_words(words: &[Word]) -> String {
    let mut out = String::new();
    for w in words {
        let text = w.text.trim();
        if text.is_empty() {
            continue;
        }
        if !out.is_empty() && !w.join {
            out.push(' ');
        }
        out.push_str(text);
    }
    out.trim().to_string()
}

type SynthFn = fn(&str, &str, &str, &Host) -> Result<Vec<u8>, RpcError>;

fn build_plugin(engine: Arc<Engine>) -> Plugin {
    let init_engine = Arc::clone(&engine);
    let tr_engine = Arc::clone(&engine);

    let spec = SpeechSpec {
        name: ENGINE_NAME.to_string(),
        label: ENGINE_LABEL.to_string(),
        synthesize: false,
        transcribe: true,
        sample_rate: 0,
        voices: Vec::new(),
    };

    let no_synth: Option<SynthFn> = None;

    Plugin::new()
        .on_init(move |info, host| {
            init_engine.configure(&info, host);
            init_engine.warm_up(host.clone());
            Ok(())
        })
        .speech(
            spec,
            no_synth,
            Some(move |pcm: &[u8], rate: u32, lang: &str, _host: &Host| {
                tr_engine.transcribe(pcm, rate, lang)
            }),
        )
}

fn main() {
    let plugin = build_plugin(Arc::new(Engine::new()));
    if let Err(err) = plugin.run() {
        eprintln!("tinyasr plugin error: {err}");
        std::process::exit(1);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use flate2::Compression;
    use flate2::write::GzEncoder;
    use std::io::{BufReader, Cursor, Write};

    #[test]
    fn pcm_conversion_handles_extremes_and_odd_tail() {
        let mut pcm = Vec::new();
        pcm.extend_from_slice(&0i16.to_le_bytes());
        pcm.extend_from_slice(&16384i16.to_le_bytes());
        pcm.extend_from_slice(&(-32768i16).to_le_bytes());
        pcm.push(0xFF); // stray trailing byte is ignored safely

        let samples = pcm_s16le_to_f32(&pcm);
        assert_eq!(samples.len(), 3);
        assert!((samples[0] - 0.0).abs() < 1e-6);
        assert!((samples[1] - 0.5).abs() < 1e-6);
        assert!((samples[2] + 1.0).abs() < 1e-6);
    }

    #[test]
    fn resample_identity_and_downsampling() {
        let input = vec![0.0, 0.25, 0.5, 0.75, 1.0, 0.75];
        assert_eq!(resample_linear(&input, 16000, 16000), input);

        // 48 kHz -> 16 kHz is 3x shorter.
        let down = resample_linear(&input, 48000, 16000);
        assert_eq!(down.len(), 2);
        assert!((down[0] - 0.0).abs() < 1e-6);
        assert!((down[1] - 0.75).abs() < 1e-6);

        assert!(resample_linear(&[], 48000, 16000).is_empty());
    }

    #[test]
    fn language_selection_normalizes_bcp47() {
        let avail = ["en", "ru", "uk"];
        assert_eq!(pick_languages(&avail, "ru-RU", "en"), vec!["ru"]);
        assert_eq!(pick_languages(&avail, "EN_US", "ru"), vec!["en"]);
        // Unsupported requested language falls back to configured default.
        assert_eq!(pick_languages(&avail, "he-IL", "ru"), vec!["ru"]);
        // When neither matches, falls back to the model's first language.
        assert_eq!(pick_languages(&avail, "de-DE", "fr"), vec!["en"]);
    }

    #[test]
    fn model_path_selection_uses_per_language_override() {
        let mut models = HashMap::new();
        models.insert("he".to_string(), PathBuf::from("/opt/he.tzf.gz"));
        let cfg = Config {
            model: PathBuf::from("/opt/en-ru-uk.tzf.gz"),
            models,
            ..Config::default()
        };
        assert_eq!(cfg.model_path_for("he-IL"), Path::new("/opt/he.tzf.gz"));
        assert_eq!(
            cfg.model_path_for("ru-RU"),
            Path::new("/opt/en-ru-uk.tzf.gz")
        );
    }

    #[test]
    fn format_words_respects_join_flag() {
        let words = vec![
            Word {
                text: "Привет,".into(),
                start: 0.0,
                end: 0.4,
                join: false,
            },
            Word {
                text: "мир!".into(),
                start: 0.5,
                end: 0.9,
                join: false,
            },
            Word {
                text: "中".into(),
                start: 1.0,
                end: 1.1,
                join: false,
            },
            Word {
                text: "文".into(),
                start: 1.1,
                end: 1.2,
                join: true,
            },
        ];
        assert_eq!(format_words(&words), "Привет, мир! 中文");
    }

    #[test]
    fn gunzip_handles_compressed_and_plain_bytes() {
        let plain = b"hello tinyasr";
        assert_eq!(maybe_gunzip(plain).unwrap(), plain);

        let mut enc = GzEncoder::new(Vec::new(), Compression::fast());
        enc.write_all(plain).unwrap();
        let gz = enc.finish().unwrap();
        assert_eq!(maybe_gunzip(&gz).unwrap(), plain);
    }

    #[test]
    fn initialize_declares_transcriber_and_empty_audio_returns_empty() {
        let input = concat!(
            r#"{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocol":1,"host":"server","plugin_dir":"/nonexistent","config":{"default_language":"ru"}}}"#,
            "\n",
            r#"{"jsonrpc":"2.0","id":2,"method":"speech.transcribe","params":{"engine":"tinyasr","audio":"","sample_rate":16000,"language":"ru-RU"}}"#,
            "\n",
            r#"{"jsonrpc":"2.0","id":3,"method":"shutdown","params":{}}"#,
            "\n"
        );

        let shared_out = Arc::new(Mutex::new(Vec::<u8>::new()));
        struct BufWriter(Arc<Mutex<Vec<u8>>>);
        impl Write for BufWriter {
            fn write(&mut self, buf: &[u8]) -> std::io::Result<usize> {
                self.0.lock().unwrap().extend_from_slice(buf);
                Ok(buf.len())
            }
            fn flush(&mut self) -> std::io::Result<()> {
                Ok(())
            }
        }

        let plugin = build_plugin(Arc::new(Engine::new()));
        plugin
            .run_io(
                BufReader::new(Cursor::new(input.as_bytes())),
                Box::new(BufWriter(Arc::clone(&shared_out))),
            )
            .unwrap();

        let deadline = std::time::Instant::now() + std::time::Duration::from_secs(2);
        let replies = loop {
            let text = String::from_utf8(shared_out.lock().unwrap().clone()).unwrap();
            let parsed: Vec<Value> = text
                .lines()
                .filter_map(|l| serde_json::from_str::<Value>(l).ok())
                .filter(|v| v.get("id").is_some())
                .collect();
            if parsed.iter().any(|v| v["id"] == 1) && parsed.iter().any(|v| v["id"] == 2) {
                break parsed;
            }
            assert!(
                std::time::Instant::now() < deadline,
                "timed out waiting for JSON-RPC replies; got: {text}"
            );
            std::thread::sleep(std::time::Duration::from_millis(5));
        };

        let init = replies.iter().find(|v| v["id"] == 1).expect("init reply");
        assert_eq!(init["result"]["speech"][0]["name"], "tinyasr");
        assert_eq!(init["result"]["speech"][0]["transcribe"], true);
        assert!(init["result"]["speech"][0].get("synthesize").is_none());

        let tr = replies
            .iter()
            .find(|v| v["id"] == 2)
            .expect("transcribe reply");
        assert_eq!(tr["result"]["text"], "");
    }
}
