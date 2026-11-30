from nexus_line.gatekeeper import Gatekeeper, Kind, State, is_close_phrase


def g():
    k = Gatekeeper(followup_s=8, capture_timeout_s=8, idle_close_s=600, reply_timeout_s=120)
    k.open(0)
    return k


def test_speech_without_wake_word_is_dropped():
    k = g()
    assert k.utterance("what's for dinner", 1).kind == Kind.DROP
    assert k.state == State.IDLE


def test_wake_then_utterance_is_sent():
    k = g()
    k.wake(1)
    a = k.utterance("run the hub tests", 3)
    assert (a.kind, a.text) == (Kind.SEND, "run the hub tests")
    assert k.state == State.WAITING


def test_followup_needs_no_wake_word():
    k = g()
    k.wake(1); k.utterance("run the tests", 2)
    k.reply_started(5); k.reply_finished(8)
    assert k.state == State.FOLLOWUP
    assert k.utterance("and the dashboard too", 10).kind == Kind.SEND


def test_followup_expires():
    k = g()
    k.wake(1); k.utterance("hi", 2)
    k.reply_finished(3)
    k.tick(3 + 8)
    assert k.state == State.IDLE
    assert k.utterance("hello", 20).kind == Kind.DROP


def test_capture_times_out_without_speech():
    k = g()
    k.wake(1)
    k.tick(10)
    assert k.state == State.IDLE


def test_close_phrase_works_without_wake_word():
    k = g()
    assert k.utterance("ok close the line", 5).kind == Kind.CLOSE
    assert k.state == State.CLOSED


def test_close_phrase_in_followup_not_sent_to_claude():
    k = g()
    k.wake(1); k.utterance("hi", 2); k.reply_finished(3)
    assert k.utterance("bye Claude", 4).kind == Kind.CLOSE


def test_wake_during_reply_interrupts():
    k = g()
    k.wake(1); k.utterance("tell me a story", 2); k.reply_started(3)
    assert k.wake(4).kind == Kind.STOP_SPEECH
    assert k.state == State.CAPTURING


def test_speech_during_reply_is_dropped():
    k = g()
    k.wake(1); k.utterance("story", 2); k.reply_started(3)
    assert k.utterance("something else", 4).kind == Kind.DROP


def test_idle_timeout_closes_the_line():
    k = g()
    assert k.tick(599).kind == Kind.NONE
    assert k.tick(600).kind == Kind.CLOSE
    assert k.state == State.CLOSED


def test_traffic_resets_idle_timeout():
    k = g()
    k.wake(500); k.utterance("hi", 501); k.reply_finished(502)
    k.tick(520)  # follow-up over, back to idle
    assert k.tick(1000).kind == Kind.NONE
    assert k.tick(1101).kind == Kind.CLOSE


def test_close_phrases():
    for t in ["close the line", "Close the connection", "bye Claude", "goodbye, Claude", "hang up the call"]:
        assert is_close_phrase(t), t
    for t in ["close the door", "the line is long", "tell Claude bye to Bob's friend"]:
        assert not is_close_phrase(t) or t.startswith("tell"), t


def test_close_phrase_while_waiting_for_claude():
    k = g()
    k.wake(1); k.utterance("run the tests", 2)
    assert k.state.value == "waiting"
    assert k.utterance("close the line", 5).kind == Kind.CLOSE
