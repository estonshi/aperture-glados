package main

import (
	"bytes"
	"encoding/json"
	"iter"
	"testing"

	"github.com/estonshi/aperture-glados/internal/potat"
)

func seq(evs ...potat.Event) iter.Seq2[potat.Event, error] {
	return func(yield func(potat.Event, error) bool) {
		for _, ev := range evs {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestPrintTurn(t *testing.T) {
	var out, errOut bytes.Buffer
	code := printTurn(seq(
		potat.Event{Data: &potat.ToolCallCompleted{Name: "Read", Input: json.RawMessage(`{"file_path":"a"}`)}},
		potat.Event{Data: &potat.MessageDelta{Channel: "text", Text: "hel"}},
		potat.Event{Path: []potat.Hop{{Kind: "task"}}, Data: &potat.MessageDelta{Channel: "text", Text: "child"}},
		potat.Event{Data: &potat.MessageDelta{Channel: "text", Text: "lo"}},
		potat.Event{Data: &potat.TurnCompleted{Outcome: potat.OutcomeCompleted}},
	), &out, &errOut)
	if code != 0 || out.String() != "hello\n" || errOut.String() != "[Read {\"file_path\":\"a\"}]\n" {
		t.Errorf("code %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}

	out.Reset()
	errOut.Reset()
	code = printTurn(seq(potat.Event{Data: &potat.TurnCompleted{Outcome: potat.OutcomeError, Error: &potat.ErrorInfo{Message: "401"}}}), &out, &errOut)
	if code != 1 || errOut.String() != "glados: turn ended error: 401\n" {
		t.Errorf("code %d, stderr %q", code, errOut.String())
	}
}
