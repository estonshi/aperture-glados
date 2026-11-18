package main

import (
	"slices"
	"testing"
)

func TestParseArgs(t *testing.T) {
	o, err := parseArgs([]string{"--model", "m", "-p", "hello", "--allowedTools", "Bash(git status)", "Read", "--allowed-tools=Edit", "--add-dir", "a", "b", "--permission-mode", "manual"})
	if err != nil {
		t.Fatal(err)
	}
	if !o.run.Print || o.run.Prompt != "hello" || o.flags.Model != "m" || o.flags.PermissionMode != "default" {
		t.Errorf("parsed %+v", o)
	}
	if !slices.Equal(o.flags.AllowedTools, []string{"Bash(git status)", "Read", "Edit"}) || !slices.Equal(o.flags.AddDirs, []string{"a", "b"}) {
		t.Errorf("allowed %q, dirs %q", o.flags.AllowedTools, o.flags.AddDirs)
	}

	// 和 Claude Code 一样：可变参数会吃掉后面的提示词，提示词要写在前面或用 -- 隔开。
	o, _ = parseArgs([]string{"-p", "--disallowedTools", "Bash(rm *)", "prompt"})
	if o.run.Prompt != "" || len(o.flags.DisallowedTools) != 2 {
		t.Errorf("variadic: prompt %q, rules %q", o.run.Prompt, o.flags.DisallowedTools)
	}
	o, _ = parseArgs([]string{"-p", "--disallowedTools", "Bash(rm *)", "--", "prompt"})
	if o.run.Prompt != "prompt" {
		t.Errorf("after --: prompt %q", o.run.Prompt)
	}

	o, _ = parseArgs([]string{"-r", "--model", "m"})
	if !o.run.Resume || o.run.ResumeID != "" {
		t.Errorf("resume without id: %+v", o.run)
	}
	o, _ = parseArgs([]string{"--resume", "ses_1", "-c=false"})
	if o != nil {
		t.Error("a bool option with a value should fail")
	}
	o, _ = parseArgs([]string{"--resume", "ses_1", "--fork-session", "--session-id", "x"})
	if o.run.ResumeID != "ses_1" || !o.run.ForkSession || o.flags.SessionID != "x" || o.flags.ResumeSessionID != "ses_1" {
		t.Errorf("resume: %+v %+v", o.run, o.flags)
	}
	o, _ = parseArgs([]string{"--agent", "Explore", "hi"})
	if o.flags.Agent != "Explore" || o.run.Prompt != "hi" {
		t.Errorf("agent: %+v %+v", o.run, o.flags)
	}
	o, _ = parseArgs([]string{"-r"})
	if o.flags.ResumeSessionID != "" {
		t.Errorf("resume without id should not pin a session: %q", o.flags.ResumeSessionID)
	}
	o, _ = parseArgs([]string{"--dangerously-skip-permissions", "--permission-mode", "plan"})
	if o.flags.PermissionMode != "bypassPermissions" {
		t.Errorf("skip permissions: %q", o.flags.PermissionMode)
	}

	for _, bad := range [][]string{
		{"--nope"},
		{"a", "b"},
		{"--model"},
		{"-c", "-r"},
		{"--resume", "x", "--session-id", "y"},
		{"--output-format", "stream-json"},
	} {
		if _, err := parseArgs(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}
