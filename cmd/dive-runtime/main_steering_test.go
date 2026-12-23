package main

import (
	"bufio"
	"encoding/json"
	"strings"
	"testing"
)

func TestReadStdinBootstrapPreservesFollowingSteeringFrames(t *testing.T) {
	input := "{\"ticket_path\":\"/tmp/runtime.ticket\",\"prompt\":\"initial goal\"}\n" +
		"{\"action\":\"steer\",\"prompt\":\"updated goal\"}\n"
	boot, reader, err := readStdinBootstrap(strings.NewReader(input))
	if err != nil {
		t.Fatalf("readStdinBootstrap: %v", err)
	}
	if boot.TicketPath != "/tmp/runtime.ticket" || boot.Prompt != "initial goal" {
		t.Fatalf("unexpected bootstrap: %+v", boot)
	}
	scanner := bufio.NewScanner(reader)
	if !scanner.Scan() {
		t.Fatal("expected retained steering frame after bootstrap")
	}
	action, prompt, err := decodeStdinControlLine(scanner.Bytes())
	if err != nil || action != "steer" || prompt != "updated goal" {
		t.Fatalf("decoded steering frame = %q %q, err=%v", action, prompt, err)
	}
}

func TestDecodeStdinControlLineStrictlyValidatesSteering(t *testing.T) {
	valid, err := json.Marshal(struct {
		Action string `json:"action"`
		Prompt string `json:"prompt"`
	}{Action: "steer", Prompt: "updated goal"})
	if err != nil {
		t.Fatal(err)
	}
	action, prompt, err := decodeStdinControlLine(valid)
	if err != nil || action != "steer" || prompt != "updated goal" {
		t.Fatalf("valid steering decode = %q %q, err=%v", action, prompt, err)
	}

	for _, raw := range []string{
		`{"action":"cancel","prompt":"updated goal"}`,
		`{"action":"steer","prompt":"updated goal","secret":"no"}`,
		`{"action":"steer","prompt":"updated goal"}{}`,
		`{"action":"steer","prompt":"   "}`,
	} {
		if _, _, err := decodeStdinControlLine([]byte(raw)); err == nil {
			t.Fatalf("expected invalid control line to fail: %s", raw)
		}
	}
	tooLong, _ := json.Marshal(struct {
		Action string `json:"action"`
		Prompt string `json:"prompt"`
	}{Action: "steer", Prompt: strings.Repeat("x", maxStdinSteerPromptBytes+1)})
	if _, _, err := decodeStdinControlLine(tooLong); err == nil {
		t.Fatal("expected oversized prompt to fail closed")
	}
}
