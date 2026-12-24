// Copyright 2026 The Marusya-Gemini Authors.
// SPDX-License-Identifier: Apache-2.0
//
// kws - Marusia wakeword spotter using the original stock TFLite model.
//
// Protocol (stdin/stdout, same shape as wwd):
//   stdin : raw s16le mono PCM (48 kHz by default, or --rate 16000)
//   stdout: one JSON object per line
//     {"event":"ready"}
//     {"event":"detection","score":0.997,"avg_score":0.997}
//     {"event":"score","score":0.12}     (only with --verbose)
//
// The audio front end reproduces the stock voice-agent implementation
// (Spotter.cpp): 16 kHz, 640-sample (40 ms) Hann window, 160-sample hop,
// 2048-point real FFT, 40 triangular mel filters on 0..8 kHz, and
// 10*log10(max(mel,1e-10)) dB features. The model is the stock
// /usr/share/voice-agent/model.bin streaming TFLite keyword spotter.
#include <cerrno>
#include <cmath>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <ctime>
#include <string>
#include <vector>
#include <unistd.h>

#include "tensorflow/lite/interpreter.h"
#include "tensorflow/lite/model_builder.h"
#include "tensorflow/lite/kernels/register.h"
#include "tensorflow/lite/signature_runner.h"

namespace {

constexpr double kPi = 3.14159265358979323846;
constexpr int kSampleRate = 16000;
constexpr int kFrameSize = 640;    // 40 ms
constexpr int kHopSize = 160;      // 10 ms
constexpr int kFFTSize = 2048;
constexpr int kNumMels = 40;
constexpr int kChunkFrames = 8;    // model input is [1,8,40]

// ---------------------------------------------------------------------------
// 48 kHz -> 16 kHz decimator (63-tap Blackman-windowed sinc, cutoff 7 kHz).
class Decimator {
 public:
  Decimator() {
    const int kTaps = 63;
    const int center = kTaps / 2;
    const double fs = 48000.0, fc = 7000.0;
    double sum = 0.0;
    taps_.resize(kTaps);
    for (int i = 0; i < kTaps; ++i) {
      double n = i - center;
      double sinc = (n == 0.0) ? 2.0 * fc / fs : std::sin(2.0 * kPi * fc / fs * n) / (kPi * n);
      double w = 0.42 - 0.5 * std::cos(2.0 * kPi * i / (kTaps - 1)) +
                 0.08 * std::cos(4.0 * kPi * i / (kTaps - 1));
      taps_[i] = sinc * w;
      sum += taps_[i];
    }
    for (float& t : taps_) t = static_cast<float>(t / sum);
    hist_.assign(kTaps, 0.0f);
    pos_ = 0;
    phase_ = 0;
  }

  // Pushes one 48 kHz sample, returns true when a 16 kHz sample is ready.
  bool Push(float x, float* out) {
    hist_[pos_] = x;
    pos_ = (pos_ + 1) % static_cast<int>(hist_.size());
    if (phase_ != 0) {
      phase_ = (phase_ + 1) % 3;
      return false;
    }
    phase_ = (phase_ + 1) % 3;
    float acc = 0.0f;
    const int n = static_cast<int>(hist_.size());
    int idx = pos_ - 1;
    if (idx < 0) idx += n;
    for (int i = 0; i < n; ++i) {
      acc += hist_[idx] * taps_[i];
      if (--idx < 0) idx += n;
    }
    *out = acc;
    return true;
  }

 private:
  std::vector<float> taps_;
  std::vector<float> hist_;
  int pos_;
  int phase_;
};

// ---------------------------------------------------------------------------
// Iterative radix-2 complex FFT.
class FFT {
 public:
  explicit FFT(int n) : n_(n), rev_(n), cos_(n / 2), sin_(n / 2) {
    int bits = 0;
    while ((1 << bits) < n) ++bits;
    for (int i = 0; i < n; ++i) {
      int r = 0;
      for (int b = 0; b < bits; ++b) r |= ((i >> b) & 1) << (bits - 1 - b);
      rev_[i] = r;
    }
    for (int i = 0; i < n / 2; ++i) {
      cos_[i] = std::cos(-2.0 * kPi * i / n);
      sin_[i] = std::sin(-2.0 * kPi * i / n);
    }
  }

  void Run(std::vector<float>& re, std::vector<float>& im) {
    for (int i = 0; i < n_; ++i) {
      int j = rev_[i];
      if (j > i) {
        std::swap(re[i], re[j]);
        std::swap(im[i], im[j]);
      }
    }
    for (int len = 2; len <= n_; len <<= 1) {
      int half = len >> 1;
      int step = n_ / len;
      for (int i = 0; i < n_; i += len) {
        for (int k = 0; k < half; ++k) {
          float wr = cos_[k * step], wi = sin_[k * step];
          int a = i + k, b = a + half;
          float xr = re[b] * wr - im[b] * wi;
          float xi = re[b] * wi + im[b] * wr;
          re[b] = re[a] - xr;
          im[b] = im[a] - xi;
          re[a] += xr;
          im[a] += xi;
        }
      }
    }
  }

 private:
  int n_;
  std::vector<int> rev_;
  std::vector<float> cos_, sin_;
};

// ---------------------------------------------------------------------------
// Feature extractor: log-mel dB, exactly the stock pipeline.
class FrontEnd {
 public:
  FrontEnd() : fft_(kFFTSize), win_(kFrameSize), re_(kFFTSize), im_(kFFTSize),
               accum_(kFrameSize), mel_(kNumMels), mel_out_(kNumMels) {
    for (int i = 0; i < kFrameSize; ++i)
      win_[i] = 0.5f - 0.5f * std::cos(2.0 * kPi * i / kFrameSize);
    BuildMel();
  }

  // Appends 16 kHz samples; calls cb(features[40]) for every complete frame.
  template <typename F>
  void Push(const float* x, int n, F&& cb) {
    for (int i = 0; i < n; ++i) {
      accum_[fill_++] = x[i];
      if (fill_ == kFrameSize) {
        ComputeFrame(cb);
        std::memmove(accum_.data(), accum_.data() + kHopSize,
                     (kFrameSize - kHopSize) * sizeof(float));
        fill_ -= kHopSize;
      }
    }
  }

 private:
  void BuildMel() {
    const double fmax = kSampleRate / 2.0;
    const double melmax = 2595.0 * std::log10(1.0 + fmax / 700.0);
    std::vector<double> hz(kNumMels + 2);
    for (int i = 0; i < kNumMels + 2; ++i)
      hz[i] = 700.0 * (std::pow(10.0, (i * melmax / (kNumMels + 1)) / 2595.0) - 1.0);
    mel_w_.assign((kFFTSize / 2 + 1) * kNumMels, 0.0f);
    for (int b = 0; b <= kFFTSize / 2; ++b) {
      double f = static_cast<double>(b) * kSampleRate / kFFTSize;
      float* row = &mel_w_[b * kNumMels];
      for (int m = 0; m < kNumMels; ++m) {
        double lo = hz[m], ce = hz[m + 1], hi = hz[m + 2];
        double up = (f - lo) / (ce - lo);
        double down = (hi - f) / (hi - ce);
        double v = std::fmin(up, down);
        row[m] = static_cast<float>(v < 0.0 ? 0.0 : v);
      }
    }
  }

  template <typename F>
  void ComputeFrame(F&& cb) {
    for (int i = 0; i < kFFTSize; ++i) {
      re_[i] = 0.0f;
      im_[i] = 0.0f;
    }
    for (int i = 0; i < kFrameSize; ++i) re_[i] = accum_[i] * win_[i];
    fft_.Run(re_, im_);
    for (int b = 0; b <= kFFTSize / 2; ++b) {
      float p = re_[b] * re_[b] + im_[b] * im_[b];
      const float* w = &mel_w_[b * kNumMels];
      for (int m = 0; m < kNumMels; ++m) mel_[m] += p * w[m];
    }
    for (int m = 0; m < kNumMels; ++m) {
      float v = mel_[m];
      if (v < 1e-10f) v = 1e-10f;
      mel_out_[m] = 10.0f * std::log10(v);
      mel_[m] = 0.0f;
    }
    cb(mel_out_.data());
  }

  FFT fft_;
  std::vector<float> win_, re_, im_, accum_, mel_, mel_out_;
  std::vector<float> mel_w_;
  int fill_ = 0;
};

struct Args {
  std::string model = "/tmp/marusya/kws/model.bin";
  double threshold = 0.994;
  double sp_threshold = 0.2;
  int cooldown_ms = 900;
  int rate = 48000;
  bool verbose = false;
  std::string wav;
};

double NowMs() {
  struct timespec ts;
  clock_gettime(CLOCK_MONOTONIC, &ts);
  return ts.tv_sec * 1000.0 + ts.tv_nsec / 1e6;
}

struct Spotter {
  std::unique_ptr<tflite::FlatBufferModel> model;
  tflite::ops::builtin::BuiltinOpResolver resolver;
  std::unique_ptr<tflite::Interpreter> interp;
  tflite::SignatureRunner* runner = nullptr;
  const TfLiteTensor* out_pos = nullptr;
  const TfLiteTensor* out_unint = nullptr;

  bool Init(const std::string& path) {
    model = tflite::FlatBufferModel::BuildFromFile(path.c_str());
    if (!model) {
      std::fprintf(stderr, "kws: cannot load model %s\n", path.c_str());
      return false;
    }
    return Build();
  }

  bool Build() {
    interp.reset();
    runner = nullptr;
    out_pos = nullptr;
    out_unint = nullptr;
    tflite::InterpreterBuilder builder(*model, resolver);
    if (builder(&interp) != kTfLiteOk || !interp) {
      std::fprintf(stderr, "kws: interpreter build failed\n");
      return false;
    }
    interp->SetNumThreads(1);
    if (interp->AllocateTensors() != kTfLiteOk) {
      std::fprintf(stderr, "kws: AllocateTensors failed\n");
      return false;
    }
    runner = interp->GetSignatureRunner("serving_default");
    if (!runner) {
      std::fprintf(stderr, "kws: no serving_default signature\n");
      return false;
    }
    out_pos = runner->output_tensor("pos_neg_probs");
    out_unint = runner->output_tensor("int_unint_probs");
    const TfLiteTensor* in = runner->input_tensor("args_0");
    if (!in || !out_pos || !out_unint) {
      std::fprintf(stderr, "kws: signature tensors missing\n");
      return false;
    }
    if (in->type != kTfLiteFloat32 || !in->dims || in->dims->size != 3 ||
        in->dims->data[1] != kChunkFrames || in->dims->data[2] != kNumMels ||
        in->bytes < static_cast<size_t>(kChunkFrames * kNumMels) * sizeof(float)) {
      std::fprintf(stderr, "kws: unexpected input tensor shape\n");
      return false;
    }
    const size_t min_out_bytes = static_cast<size_t>(kChunkFrames * 2) * sizeof(float);
    if (out_pos->type != kTfLiteFloat32 || out_pos->bytes < min_out_bytes ||
        out_unint->type != kTfLiteFloat32 || out_unint->bytes < min_out_bytes) {
      std::fprintf(stderr, "kws: unexpected output tensor shape\n");
      return false;
    }
    return true;
  }

  bool Reset() {
    // Recreate the interpreter: TFLite streaming state lives in resource
    // variables that only the init subgraph zeroes.
    return Build();
  }

  // Runs one 8x40 chunk; returns max positive probability.
  float Run(const float* features, float* pos_out, float* unint_out) {
    TfLiteTensor* in = runner->input_tensor("args_0");
    std::memcpy(in->data.f, features, kChunkFrames * kNumMels * sizeof(float));
    if (runner->Invoke() != kTfLiteOk) {
      std::fprintf(stderr, "kws: invoke failed\n");
      return 0.0f;
    }
    const float* pos = out_pos->data.f;
    const float* unint = out_unint->data.f;
    float best = -1.0f;
    int best_i = 0;
    for (int i = 0; i < kChunkFrames; ++i) {
      float p = pos[i * 2 + 1];
      if (p > best) { best = p; best_i = i; }
    }
    if (pos_out) *pos_out = best;
    if (unint_out) *unint_out = unint[best_i * 2 + 1];
    return best;
  }
};

bool LoadWav(const std::string& path, std::vector<int16_t>* out, int* rate) {
  FILE* f = std::fopen(path.c_str(), "rb");
  if (!f) return false;
  char hdr[12];
  if (std::fread(hdr, 1, 12, f) != 12 || std::memcmp(hdr, "RIFF", 4) || std::memcmp(hdr + 8, "WAVE", 4)) {
    std::fclose(f); return false;
  }
  bool got_fmt = false, got_data = false;
  while (!got_data) {
    char ck[8];
    if (std::fread(ck, 1, 8, f) != 8) break;
    uint32_t sz;
    std::memcpy(&sz, ck + 4, 4);
    if (!std::memcmp(ck, "fmt ", 4)) {
      if (sz < 16) { std::fclose(f); return false; }
      uint16_t fmt, chans, bits;
      uint32_t sr;
      if (std::fread(&fmt, 2, 1, f) != 1 || std::fread(&chans, 2, 1, f) != 1 ||
          std::fread(&sr, 4, 1, f) != 1 || std::fseek(f, 6, SEEK_CUR) != 0 ||
          std::fread(&bits, 2, 1, f) != 1) {
        std::fclose(f); return false;
      }
      if (sz > 16) std::fseek(f, sz - 16, SEEK_CUR);
      if (fmt != 1 || chans != 1 || bits != 16) { std::fclose(f); return false; }
      *rate = static_cast<int>(sr);
      got_fmt = true;
    } else if (!std::memcmp(ck, "data", 4)) {
      if (!got_fmt) { std::fclose(f); return false; }
      std::vector<char> buf(sz);
      size_t n = std::fread(buf.data(), 1, sz, f);
      out->resize(n / 2);
      std::memcpy(out->data(), buf.data(), n / 2 * 2);
      got_data = true;
    } else {
      std::fseek(f, sz + (sz & 1), SEEK_CUR);
    }
  }
  std::fclose(f);
  return got_fmt && got_data;
}

int RunWav(const Args& args) {
  std::vector<int16_t> pcm;
  int rate = 0;
  if (!LoadWav(args.wav, &pcm, &rate)) {
    std::fprintf(stderr, "kws: cannot read %s (need mono s16 wav)\n", args.wav.c_str());
    return 1;
  }
  if (rate != 16000 && rate != 48000) {
    std::fprintf(stderr, "kws: unsupported wav sample rate %d Hz (need 16000 or 48000)\n", rate);
    return 1;
  }
  std::fprintf(stderr, "kws: wav %zu samples @ %d Hz\n", pcm.size(), rate);
  Spotter sp;
  if (!sp.Init(args.model)) return 1;
  FrontEnd fe;
  Decimator dec;
  std::vector<float> fifo;
  fifo.reserve(kChunkFrames * kNumMels);
  float max_score = 0.0f;
  auto on_frame = [&](const float* f) {
    fifo.insert(fifo.end(), f, f + kNumMels);
    while (fifo.size() >= kChunkFrames * kNumMels) {
      float pos = 0, unint = 0;
      sp.Run(fifo.data(), &pos, &unint);
      if (args.verbose)
        std::fprintf(stderr, "chunk score=%.4f unint=%.4f\n", pos, unint);
      if (pos > max_score) max_score = pos;
      fifo.erase(fifo.begin(), fifo.begin() + kChunkFrames * kNumMels);
    }
  };
  std::vector<float> x;
  x.reserve(pcm.size());
  for (int16_t s : pcm) {
    float v = static_cast<float>(s) / 32767.0f;
    float d;
    if (rate == 16000) {
      x.push_back(v);
    } else if (dec.Push(v, &d)) {
      x.push_back(d);
    }
  }
  fe.Push(x.data(), static_cast<int>(x.size()), on_frame);
  std::printf("max_score %.4f\n", max_score);
  return 0;
}

int RunStdin(const Args& args) {
  if (args.rate != 16000 && args.rate != 48000) {
    std::fprintf(stderr, "kws: unsupported --rate %d (need 16000 or 48000)\n", args.rate);
    return 1;
  }
  Spotter sp;
  if (!sp.Init(args.model)) return 1;
  std::printf("{\"event\":\"ready\"}\n");
  std::fflush(stdout);

  FrontEnd fe;
  Decimator dec;
  std::vector<float> fifo;
  fifo.reserve(kChunkFrames * kNumMels);
  double last_detect = -1e9;
  bool reset_failed = false;
  // The streaming model emits an initial transient while its recurrent state
  // settles; the stock pipeline never sees it because audio is already
  // running when the spotter starts. Ignore detections for a short warm-up.
  double warmup_until = NowMs() + 1500.0;

  auto on_frame = [&](const float* f) {
    if (reset_failed) return;
    fifo.insert(fifo.end(), f, f + kNumMels);
    while (fifo.size() >= kChunkFrames * kNumMels) {
      float pos = 0, unint = 0;
      sp.Run(fifo.data(), &pos, &unint);
      if (args.verbose) {
        std::printf("{\"event\":\"score\",\"score\":%.4f,\"avg_score\":%.4f}\n", pos, unint);
        std::fflush(stdout);
      }
      double now = NowMs();
      if (now >= warmup_until && pos >= args.threshold && unint >= args.sp_threshold &&
          now - last_detect >= args.cooldown_ms) {
        last_detect = now;
        std::printf("{\"event\":\"detection\",\"score\":%.4f,\"avg_score\":%.4f}\n", pos, unint);
        std::fflush(stdout);
        fifo.clear();
        if (!sp.Reset()) {
          reset_failed = true;
          return;
        }
        warmup_until = NowMs() + 1500.0;
        return;
      }
      fifo.erase(fifo.begin(), fifo.begin() + kChunkFrames * kNumMels);
    }
  };

  // Keep a 1-byte carry slot at raw[0] so odd-length pipe reads never
  // misalign S16LE sample boundaries.
  std::vector<uint8_t> raw(8192 + 1);
  bool has_carry = false;
  std::vector<float> samples;
  std::vector<float> ds;
  while (!reset_failed) {
    size_t offset = has_carry ? 1 : 0;
    ssize_t n = ::read(STDIN_FILENO, raw.data() + offset, raw.size() - offset);
    if (n < 0) {
      if (errno == EINTR) continue;
      break;
    }
    if (n == 0) break;
    size_t total = offset + static_cast<size_t>(n);
    int count = static_cast<int>(total / 2);
    samples.resize(count);
    for (int i = 0; i < count; ++i) {
      int16_t s;
      std::memcpy(&s, raw.data() + i * 2, 2);
      samples[i] = static_cast<float>(s) / 32767.0f;
    }
    has_carry = (total & 1) != 0;
    if (has_carry) {
      raw[0] = raw[total - 1];
    }
    if (count == 0) continue;
    if (args.rate == 16000) {
      // The agent feeds the spotter 16 kHz PCM: no decimation needed.
      fe.Push(samples.data(), count, on_frame);
      continue;
    }
    ds.clear();
    ds.reserve(count / 3 + 2);
    for (int i = 0; i < count; ++i) {
      float v;
      if (dec.Push(samples[i], &v)) ds.push_back(v);
    }
    fe.Push(ds.data(), static_cast<int>(ds.size()), on_frame);
  }
  return reset_failed ? 1 : 0;
}

}  // namespace

int main(int argc, char** argv) {
  Args args;
  bool wav_mode = false;
  std::string cmd;
  for (int i = 1; i < argc; ++i) {
    std::string a = argv[i];
    auto next = [&]() -> std::string { return (i + 1 < argc) ? argv[++i] : ""; };
    if (a == "detect") { cmd = a; }
    else if (a == "--model") args.model = next();
    else if (a == "--threshold") args.threshold = std::atof(next().c_str());
    else if (a == "--sp-threshold") args.sp_threshold = std::atof(next().c_str());
    else if (a == "--cooldown-ms") args.cooldown_ms = std::atoi(next().c_str());
    else if (a == "--rate") args.rate = std::atoi(next().c_str());
    else if (a == "--wav") { args.wav = next(); wav_mode = true; }
    else if (a == "--verbose" || a == "-v") args.verbose = true;
    else if (a == "--help" || a == "-h") {
      std::printf("usage: kws detect --model FILE [--rate 16000|48000] [--threshold F] [--sp-threshold F] [--cooldown-ms N] [--verbose]\n"
                  "       kws --wav FILE --model FILE [--verbose]\n"
                  "Reads raw s16le mono PCM (default 48 kHz, or --rate) on stdin in detect mode.\n");
      return 0;
    }
  }
  if (wav_mode) return RunWav(args);
  return RunStdin(args);
}
