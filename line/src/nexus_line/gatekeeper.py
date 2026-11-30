"""The line's gatekeeper: decides which speech goes to Claude.

Pure state machine, no audio and no clocks of its own: the caller feeds it
events (wake word heard, an utterance transcribed, Claude's reply finished
playing, time passing) and acts on the Action it returns. That keeps it
testable and lets the audio plumbing change without touching the rules.

States:
  IDLE       line open, only the wake word counts; speech is dropped
  CAPTURING  wake word heard: the next utterance is for Claude
  WAITING    text sent, waiting for Claude's reply to start
  REPLYING   Claude's reply is being spoken
  FOLLOWUP   a short window after a reply: the next utterance needs no wake word
  CLOSED     the line is shut
"""
from __future__ import annotations

import re
from dataclasses import dataclass
from enum import Enum


class State(str, Enum):
    IDLE = "idle"
    CAPTURING = "capturing"
    WAITING = "waiting"
    REPLYING = "replying"
    FOLLOWUP = "followup"
    CLOSED = "closed"


class Kind(str, Enum):
    NONE = "none"
    SEND = "send"        # text for Claude
    CLOSE = "close"      # close the line
    DROP = "drop"        # speech heard and discarded (logged by the caller, never stored)
    STOP_SPEECH = "stop_speech"  # the user interrupted Claude's reply


@dataclass(frozen=True)
class Action:
    kind: Kind = Kind.NONE
    text: str = ""


NONE = Action()

# "close the line", "bye Claude", "goodbye claude", "end the line"...
_CLOSE = re.compile(
    r"\b(close|end|hang up|drop|disconnect)\b.{0,12}\b(line|connection|call)\b"
    r"|\b(bye|goodbye|good bye)\b.{0,12}\bclaude\b",
    re.I,
)


def is_close_phrase(text: str) -> bool:
    return bool(_CLOSE.search(text))


class Gatekeeper:
    def __init__(self, followup_s: float = 8.0, capture_timeout_s: float = 8.0,
                 idle_close_s: float = 600.0, reply_timeout_s: float = 120.0):
        self.followup_s = followup_s
        self.capture_timeout_s = capture_timeout_s
        self.idle_close_s = idle_close_s
        self.reply_timeout_s = reply_timeout_s
        self.state = State.IDLE
        self._since = 0.0       # when the state was entered
        self._last_msg = 0.0    # last time anything was sent to Claude (or the line opened)

    # -- lifecycle -------------------------------------------------------

    def open(self, now: float) -> None:
        self.state = State.IDLE
        self._since = self._last_msg = now

    def close(self) -> None:
        self.state = State.CLOSED

    def _to(self, state: State, now: float) -> None:
        self.state = state
        self._since = now

    # -- events ----------------------------------------------------------

    def wake(self, now: float) -> Action:
        """The wake word was heard."""
        if self.state == State.REPLYING:
            self._to(State.CAPTURING, now)
            return Action(Kind.STOP_SPEECH)
        if self.state in (State.IDLE, State.FOLLOWUP):
            self._to(State.CAPTURING, now)
        return NONE

    def utterance(self, text: str, now: float) -> Action:
        """The speaker paused and this is what they said (already transcribed)."""
        text = text.strip()
        if self.state == State.CLOSED or not text:
            return NONE
        if is_close_phrase(text):  # works in every state, wake word or not
            self._to(State.CLOSED, now)
            return Action(Kind.CLOSE)
        if self.state in (State.CAPTURING, State.FOLLOWUP):
            self._to(State.WAITING, now)
            self._last_msg = now
            return Action(Kind.SEND, text)
        if self.state == State.IDLE:
            return Action(Kind.DROP)  # no wake word: not for Claude
        # WAITING / REPLYING: speech while Claude works is not a new message.
        return Action(Kind.DROP)

    def reply_started(self, now: float) -> None:
        if self.state in (State.WAITING, State.FOLLOWUP, State.IDLE):
            self._to(State.REPLYING, now)

    def reply_finished(self, now: float) -> None:
        if self.state in (State.WAITING, State.REPLYING):
            self._to(State.FOLLOWUP, now)

    def tick(self, now: float) -> Action:
        """Time passing. Returns CLOSE when the line has been idle too long."""
        if self.state == State.CLOSED:
            return NONE
        if self.state == State.FOLLOWUP and now - self._since >= self.followup_s:
            self._to(State.IDLE, now)
        elif self.state == State.CAPTURING and now - self._since >= self.capture_timeout_s:
            self._to(State.IDLE, now)
        elif self.state in (State.WAITING, State.REPLYING) and now - self._since >= self.reply_timeout_s:
            self._to(State.IDLE, now)
        if self.state == State.IDLE and now - self._last_msg >= self.idle_close_s:
            self._to(State.CLOSED, now)
            return Action(Kind.CLOSE)
        return NONE
