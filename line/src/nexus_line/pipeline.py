"""Audio in, gatekeeper decisions out.

Feeds 16 kHz mono int16 frames (any length; they are re-chunked to 80 ms) to
the wake-word model and a voice-activity detector, cuts utterances at a
pause, transcribes them, and hands the text to the Gatekeeper.

Audio is held only for the utterance being captured. Speech that is not for
Claude is dropped here: it is never stored and never leaves the PC.
"""
from __future__ import annotations

import time
from dataclasses import dataclass, field
from typing import Callable, Optional

import numpy as np

from .gatekeeper import Action, Gatekeeper, Kind, State

RATE = 16000
CHUNK = 1280  # 80 ms, what openWakeWord wants
VAD_FRAME = 480


@dataclass
class Config:
    wake_model: str = "hey_mycroft"      # stand-in until the custom "Hey Claude" model exists
    wake_threshold: float = 0.5
    vad_threshold: float = 0.5
    end_silence_s: float = 0.7           # pause that ends an utterance
    max_utterance_s: float = 20.0
    min_utterance_s: float = 0.3
    preroll_s: float = 0.4               # audio kept from before the speech started
    whisper_model: str = "base.en"
    whisper_dir: Optional[str] = None


class Pipeline:
    def __init__(self, gate: Gatekeeper, on_action: Callable[[Action], None],
                 cfg: Config = Config(), transcribe: Optional[Callable[[np.ndarray], str]] = None,
                 wake=None, vad=None, clock: Callable[[], float] = time.monotonic):
        self.gate, self.on_action, self.cfg, self.clock = gate, on_action, cfg, clock
        self._transcribe = transcribe or self._whisper
        self._wake = wake or self._load_wake()
        self._vad = vad or self._load_vad()
        self._buf = np.zeros(0, dtype=np.int16)
        self._preroll: list[np.ndarray] = []
        self._utt: list[np.ndarray] = []
        self._in_speech = False
        self._silence = 0.0
        self._speech_s = 0.0
        self._whisper_model = None
        self.muted = False  # True while Claude's own voice plays and we can't tell it from the user

    # -- models ----------------------------------------------------------

    def _load_wake(self):
        from openwakeword.model import Model
        return Model(wakeword_models=[self.cfg.wake_model], inference_framework="onnx")

    def _load_vad(self):
        from openwakeword.vad import VAD
        return VAD()

    def _whisper(self, audio: np.ndarray) -> str:
        if self._whisper_model is None:
            from faster_whisper import WhisperModel
            self._whisper_model = WhisperModel(self.cfg.whisper_model, device="cpu", compute_type="int8",
                                               download_root=self.cfg.whisper_dir)
        segs, _ = self._whisper_model.transcribe(audio.astype(np.float32) / 32768.0, language="en", beam_size=1)
        return " ".join(s.text for s in segs).strip()

    def reset(self) -> None:
        """A new line: forget partial audio and the wake word's context."""
        self._buf = np.zeros(0, dtype=np.int16)
        self._preroll, self._utt, self._in_speech, self._silence = [], [], False, 0.0
        self._wake.reset()
        self._vad.reset_states()
        self.muted = False

    # -- audio -----------------------------------------------------------

    def feed(self, pcm: np.ndarray) -> None:
        """pcm: int16 mono 16 kHz, any length."""
        if self.gate.state == State.CLOSED:
            return
        self._buf = np.concatenate([self._buf, pcm.astype(np.int16)])
        while len(self._buf) >= CHUNK:
            chunk, self._buf = self._buf[:CHUNK], self._buf[CHUNK:]
            self._chunk(chunk)

    def _chunk(self, chunk: np.ndarray) -> None:
        now = self.clock()
        act = self.gate.tick(now)
        if act.kind != Kind.NONE:
            self.on_action(act)
            return

        # Wake word runs always: it can interrupt Claude's reply too.
        score = self._wake.predict(chunk).get(self.cfg.wake_model, 0.0) if not self.muted else 0.0
        if score >= self.cfg.wake_threshold:
            self._wake.reset()
            act = self.gate.wake(now)
            self._start_capture(chunk)
            if act.kind != Kind.NONE:
                self.on_action(act)
            return

        if self.muted:
            return
        speech = self._vad.predict(chunk[: len(chunk) // VAD_FRAME * VAD_FRAME], VAD_FRAME) >= self.cfg.vad_threshold
        dur = len(chunk) / RATE
        if speech:
            if not self._in_speech:
                self._in_speech = True
                self._utt = list(self._preroll)
                self._speech_s = 0.0
            self._utt.append(chunk)
            self._speech_s += dur
            self._silence = 0.0
        elif self._in_speech:
            self._utt.append(chunk)
            self._silence += dur
            total = sum(len(c) for c in self._utt) / RATE
            if self._silence >= self.cfg.end_silence_s or total >= self.cfg.max_utterance_s:
                self._finish()
        else:
            self._preroll.append(chunk)
            keep = max(1, int(self.cfg.preroll_s * RATE / CHUNK))
            self._preroll = self._preroll[-keep:]

    def _start_capture(self, chunk: np.ndarray) -> None:
        """The wake word was heard: the speech after it is the message, not the wake word itself."""
        self._in_speech = False
        self._utt, self._preroll, self._silence = [], [], 0.0
        self._vad.reset_states()

    def _finish(self) -> None:
        audio = np.concatenate(self._utt)
        self._in_speech, self._utt, self._silence = False, [], 0.0
        if self._speech_s < self.cfg.min_utterance_s:
            return
        # Only utterances that can matter are transcribed: when the gate would drop
        # them anyway (idle) a cheap check is enough, but the close phrase works
        # without a wake word, so idle speech is still transcribed (and then dropped).
        text = self._transcribe(audio)
        act = self.gate.utterance(text, self.clock())
        if act.kind != Kind.NONE:
            self.on_action(act)
