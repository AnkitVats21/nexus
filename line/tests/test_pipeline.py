import numpy as np
from nexus_line.gatekeeper import Gatekeeper, Kind
from nexus_line.pipeline import CHUNK, Config, Pipeline


class FakeWake:
    def __init__(self): self.fire = False
    def predict(self, chunk):
        f, self.fire = self.fire, False
        return {"hey_mycroft": 1.0 if f else 0.0}
    def reset(self): pass


class FakeVad:
    """Loud chunks are speech."""
    def predict(self, x, frame_size=480): return 1.0 if np.abs(x).mean() > 1000 else 0.0
    def reset_states(self): pass


def make(texts):
    t = [0.0]
    out = []
    g = Gatekeeper(); g.open(0.0)
    p = Pipeline(g, out.append, Config(end_silence_s=0.24), transcribe=lambda a: texts.pop(0),
                 wake=FakeWake(), vad=FakeVad(), clock=lambda: t[0])
    def chunk(loud, wake=False):
        t[0] += 0.08
        p._wake.fire = wake
        p.feed(np.full(CHUNK, 5000 if loud else 0, dtype=np.int16))
    return p, out, chunk


def speak(chunk, n=8):
    for _ in range(n): chunk(True)
    for _ in range(4): chunk(False)


def test_speech_without_wake_word_never_reaches_claude():
    p, out, chunk = make(["what is for dinner"])
    speak(chunk)
    assert [a.kind for a in out] == [Kind.DROP]


def test_wake_then_speech_is_sent():
    p, out, chunk = make(["run the hub tests"])
    chunk(False, wake=True)
    speak(chunk)
    assert [(a.kind, a.text) for a in out] == [(Kind.SEND, "run the hub tests")]


def test_close_phrase_without_wake_word():
    p, out, chunk = make(["close the line"])
    speak(chunk)
    assert [a.kind for a in out] == [Kind.CLOSE]


def test_short_noise_is_ignored():
    p, out, chunk = make([])
    chunk(True); chunk(False); chunk(False); chunk(False); chunk(False)
    assert out == []


def test_muted_while_claude_speaks():
    p, out, chunk = make([])
    p.muted = True
    speak(chunk)
    assert out == []
