package main

import (
	"encoding/json"
	"strings"
)

// terminusReply answers Harbor's Terminus agent, which asks for its next keystrokes as JSON
// ("analysis", "plan", "commands", "task_complete") in its first prompt. Its first answer runs the
// command the task names on a "mockllm-call-shell: <command>" line; every later one marks the task
// complete (Terminus asks once more to confirm). ok is false for any other conversation.
func terminusReply(messages []chatMessage) (string, bool) {
	var first string
	assistants := 0
	for _, m := range messages {
		switch m.Role {
		case "user":
			if first == "" {
				first = string(m.Content)
			}
		case "assistant":
			assistants++
		}
	}
	if !strings.Contains(first, `"keystrokes"`) || !strings.Contains(first, `"task_complete"`) {
		return "", false
	}
	type command struct {
		Keystrokes string  `json:"keystrokes"`
		Duration   float64 `json:"duration"`
	}
	reply := struct {
		Analysis     string    `json:"analysis"`
		Plan         string    `json:"plan"`
		Commands     []command `json:"commands"`
		TaskComplete bool      `json:"task_complete"`
	}{Analysis: "mockllm", Plan: "run the task's command", Commands: []command{}}
	if cmd := shellCommand(first); cmd != "" && assistants == 0 {
		reply.Commands = append(reply.Commands, command{Keystrokes: cmd + "\n", Duration: 1})
	} else {
		reply.TaskComplete = true
	}
	b, _ := json.Marshal(reply)
	return string(b), true
}

// shellBlockReply answers a client that offers no tools but runs the shell commands it finds in
// the model's reply (Aider with --yes): the first answer to a prompt naming a command on a
// "mockllm-call-shell: <command>" line is that command in a fenced bash block. ok is false
// otherwise. Aider's requests carry example assistant turns, so earlier answers are not read; its
// later turns carry the command's output, not the line, and are echoed.
func shellBlockReply(tools []string, lastUser string) (string, bool) {
	if len(tools) > 0 {
		return "", false
	}
	cmd := shellCommand(lastUser)
	if cmd == "" {
		return "", false
	}
	return "Running the task's command:\n\n```bash\n" + cmd + "\n```\n", true
}

// writeFileMarker on a prompt line "mockllm-write-file: <path>: <content>" asks for one file's
// content, for clients that edit files from the model's text rather than run commands.
const writeFileMarker = "mockllm-write-file"

// fileListingReply answers Aider in its "whole" edit format (its system prompt asks for a *file
// listing*): the file the prompt names on a writeFileMarker line, as a listing Aider applies.
func fileListingReply(system, lastUser string) (string, bool) {
	if !strings.Contains(system, "*file listing*") {
		return "", false
	}
	for line := range strings.Lines(lastUser) {
		if _, rest, ok := strings.Cut(line, writeFileMarker+": "); ok {
			if path, content, ok := strings.Cut(strings.TrimSpace(rest), ": "); ok {
				return path + "\n```\n" + content + "\n```\n", true
			}
		}
	}
	return "", false
}
