"""The line daemon: connects to the hub, listens to the board's mic through
the gatekeeper, speaks Claude's replies with Kokoro.

    uv run python -m nexus_line.daemon --hub ws://192.168.1.21:8380/hub/edge

Protocol: docs/plans/pluto-line.md and pkg/hub/line.go.
"""
from __future__ import annotations

import argparse
import asyncio
import json
import logging
import os
import re
import threading
import time
from pathlib import Path

import numpy as np
import websockets

from .gatekeeper import Action, Gatekeeper, Kind
from .pipeline import Config, Pipeline

log = logging.getLogger("nexus-line")

CHAN_MIC, CHAN_VOICE = 1, 2
OUT_RATE = 24000
FRAME = OUT_RATE * 60 // 1000  # 60 ms of samples, what the hub queue paces by


class Speaker:
    """Kokoro TTS: text in, 24 kHz int16 frames out, sentence by sentence."""

    def __init__(self, models: Path, voice: str = "am_michael", speed: float = 1.0):
        from kokoro_onnx import Kokoro
        self.k = Kokoro(str(models / "kokoro-v1.0.onnx"), str(models / "voices-v1.0.bin"))
        self.voice, self.speed = voice, speed

    @staticmethod
    def sentences(text: str) -> list[str]:
        parts = re.split(r"(?<=[.!?])\s+", text.strip())
        return [p for p in parts if p]

    def frames(self, text: str):
        for sentence in self.sentences(text):
            audio, sr = self.k.create(sentence, voice=self.voice, speed=self.speed)
            if sr != OUT_RATE:
                import scipy.signal as sg
                audio = sg.resample_poly(audio, OUT_RATE, sr)
            pcm = (np.clip(audio, -1, 1) * 32767).astype(np.int16)
            for i in range(0, len(pcm), FRAME):
                yield pcm[i:i + FRAME]


class Line:
    def __init__(self, hub: str, token: str, models: Path, cfg: Config, voice: str):
        self.hub, self.token = hub, token
        self.gate = Gatekeeper()
        self.cfg = cfg
        self.models = models
        self.voice = voice
        self.ws = None
        self.loop: asyncio.AbstractEventLoop | None = None
        self.out: asyncio.Queue = asyncio.Queue()
        self.pipeline: Pipeline | None = None
        self.speaker: Speaker | None = None
        self._stop_speech = threading.Event()
        self._speech_lock = threading.Lock()

    # -- outgoing --------------------------------------------------------

    def _send(self, msg) -> None:
        """Thread-safe: queue a text (dict) or binary (bytes) message for the hub."""
        if self.loop:
            self.loop.call_soon_threadsafe(self.out.put_nowait, msg)

    def on_action(self, act: Action) -> None:
        if act.kind == Kind.SEND:
            log.info("to Claude: %s", act.text)
            self._send({"type": "user_text", "text": act.text})
        elif act.kind == Kind.CLOSE:
            log.info("closing the line")
            self._send({"type": "close_line"})
        elif act.kind == Kind.STOP_SPEECH:
            self._stop_speech.set()
            self._send({"type": "stop_speech"})
        elif act.kind == Kind.DROP:
            log.debug("dropped speech not for Claude")  # never logged with its text

    # -- speaking --------------------------------------------------------

    def say(self, text: str) -> None:
        threading.Thread(target=self._say, args=(text,), daemon=True).start()

    def _say(self, text: str) -> None:
        with self._speech_lock:  # replies queue up, they don't overlap
            if self.speaker is None:
                self.speaker = Speaker(self.models, self.voice)
            self._stop_speech.clear()
            now = time.monotonic()
            self.gate.reply_started(now)
            self.pipeline.muted = True
            try:
                for f in self.speaker.frames(text):
                    if self._stop_speech.is_set():
                        break
                    self._send(bytes([CHAN_VOICE, 0]) + f.tobytes())
            finally:
                self._send({"type": "reply_end"})
                # The board is still playing what we sent (up to a few seconds ahead);
                # keep the mic muted until it has had time to finish.
                time.sleep(0.5)
                self.pipeline.muted = False
                self.gate.reply_finished(time.monotonic())

    # -- main loop -------------------------------------------------------

    async def run(self) -> None:
        self.loop = asyncio.get_running_loop()
        self.pipeline = Pipeline(self.gate, self.on_action, self.cfg)
        while True:
            try:
                await self._session()
            except Exception as e:  # reconnect forever: the hub may restart
                log.warning("hub link lost: %s", e)
            await asyncio.sleep(3)

    async def _session(self) -> None:
        async with websockets.connect(self.hub, max_size=1 << 20, ping_interval=20) as ws:
            self.ws = ws
            await ws.send(json.dumps({"type": "hello", "proto": 2, "id": "line-pc", "name": "PC line",
                                      "kind": "line", "token": self.token}))
            log.info("connected to %s", self.hub)
            sender = asyncio.create_task(self._sender(ws))
            try:
                async for m in ws:
                    if isinstance(m, bytes):
                        if len(m) > 2 and m[0] == CHAN_MIC:
                            pcm = np.frombuffer(m, dtype=np.int16, offset=2)
                            await self.loop.run_in_executor(None, self.pipeline.feed, pcm)
                        continue
                    self._text(json.loads(m))
            finally:
                sender.cancel()

    async def _sender(self, ws) -> None:
        while True:
            msg = await self.out.get()
            await ws.send(msg if isinstance(msg, bytes) else json.dumps(msg))

    def _text(self, m: dict) -> None:
        t = m.get("type")
        if t == "line_open":
            log.info("line open")
            self.pipeline.reset()
            self.gate.open(time.monotonic())
        elif t == "line_closed":
            log.info("line closed (%s)", m.get("reason"))
            self._stop_speech.set()
            self.gate.close()
        elif t == "say":
            self.say(m.get("text", ""))
        elif t == "delivered":
            log.info("delivered: %s", m.get("result"))
        elif t == "rejected":
            log.error("hub refused the line daemon: %s", m.get("reason"))


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--hub", default=os.environ.get("NEXUS_PET_HUB", "ws://192.168.1.21:8380/hub/edge"))
    ap.add_argument("--token-file", default=str(Path.home() / ".config" / "nexus-pet" / "token"))
    ap.add_argument("--models", default=str(Path.home() / "projects" / "audiobook" / "models"))
    ap.add_argument("--wake-model", default="hey_mycroft")
    ap.add_argument("--voice", default="am_michael")
    ap.add_argument("--debug", action="store_true")
    a = ap.parse_args()
    logging.basicConfig(level=logging.DEBUG if a.debug else logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
    token = Path(a.token_file).read_text().strip().splitlines()[0]
    models = Path(a.models)
    cfg = Config(wake_model=a.wake_model, whisper_dir=str(models / "whisper"))
    asyncio.run(Line(a.hub, token, models, cfg, a.voice).run())


if __name__ == "__main__":
    main()
