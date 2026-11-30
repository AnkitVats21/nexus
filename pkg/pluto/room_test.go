package pluto

import (
	"context"
	"strings"
	"testing"
)

func TestCapabilitiesTool(t *testing.T) {
	tool, ok := Lookup("capabilities")
	if !ok {
		t.Fatal("capabilities tool missing")
	}
	res := tool.Run(context.Background(), nil, nil)
	if res.IsError || len(res.Content) != 1 {
		t.Fatalf("result: %+v", res)
	}
	if text := res.Content[0].Text; !strings.Contains(text, "/api/music/play") {
		t.Fatalf("page looks empty: %.80q", text)
	}
}

type fakeLine struct {
	Room
	said string
	open bool
}

func (f *fakeLine) Say(t string) bool { f.said = t; return f.open }

func TestReplyTool(t *testing.T) {
	tool, ok := Lookup("reply")
	if !ok {
		t.Fatal("reply tool missing")
	}
	f := &fakeLine{open: true}
	if res := tool.Run(context.Background(), f, []byte(`{"text":"Done."}`)); res.IsError || f.said != "Done." {
		t.Fatalf("reply: %+v said %q", res, f.said)
	}
	f.open = false
	if res := tool.Run(context.Background(), f, []byte(`{"text":"x"}`)); !strings.Contains(res.Content[0].Text, "line_closed") {
		t.Fatalf("closed line: %+v", res)
	}
	if res := tool.Run(context.Background(), nil, []byte(`{"text":""}`)); !res.IsError {
		t.Fatal("empty text accepted")
	}
}
