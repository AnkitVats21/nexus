"""Manual end-to-end check of the daemon against a fake hub (needs the audiobook models).

    HF_HUB_OFFLINE=1 PYTHONPATH=src uv run --no-sync python tests/e2e_daemon.py
"""
import asyncio, json
from pathlib import Path
import numpy as np, scipy.signal as sg, websockets
from kokoro_onnx import Kokoro
from nexus_line.daemon import Line
from nexus_line.pipeline import Config

M = Path.home() / "projects/audiobook/models"
k = Kokoro(str(M / "kokoro-v1.0.onnx"), str(M / "voices-v1.0.bin"))
def say16(t):
    a, sr = k.create(t, voice="af_heart"); return (sg.resample_poly(a, 16000, sr) * 32767).astype(np.int16)

async def main():
    log = []
    async def hub(ws):
        hello = json.loads(await ws.recv()); assert hello["kind"] == "line", hello
        await ws.send(json.dumps({"type": "welcome", "line": True}))
        await ws.send(json.dumps({"type": "line_open", "board": "b"}))
        await asyncio.sleep(1)
        async def mic(pcm):
            for i in range(0, len(pcm), 640):  # 40 ms frames like the board
                await ws.send(bytes([1, 0]) + pcm[i:i+640].tobytes()); await asyncio.sleep(0.005)
        sil = np.zeros(16000, dtype=np.int16)
        await mic(sil)
        await mic(np.concatenate([say16("hey mycroft"), np.zeros(6000, dtype=np.int16), say16("run the hub tests please"), sil, sil]))
        voice_bytes = 0
        async def reader():
            nonlocal voice_bytes
            async for m in ws:
                if isinstance(m, bytes): voice_bytes += len(m) - 2
                else: log.append(json.loads(m))
        r = asyncio.create_task(reader())
        await asyncio.sleep(6)
        await ws.send(json.dumps({"type": "say", "text": "The tests pass. Nothing failed."}))
        await asyncio.sleep(8)
        await ws.send(json.dumps({"type": "line_closed", "reason": "test"}))
        await asyncio.sleep(0.5); r.cancel()
        print("messages to hub:", [(m["type"], m.get("text")) for m in log])
        print("voice bytes:", voice_bytes, "=", round(voice_bytes / 48000, 1), "s of audio")
    async with websockets.serve(hub, "127.0.0.1", 8391, max_size=1 << 20):
        line = Line("ws://127.0.0.1:8391", "tok", M, Config(whisper_dir=str(M / "whisper")), "af_heart")
        t = asyncio.create_task(line.run())
        await asyncio.sleep(24); t.cancel()
asyncio.run(main())
