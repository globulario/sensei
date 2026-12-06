// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/globulario/sensei/golang/architecture"
)

// #392: `sensei adjudicate-answer` rewrites a dialogue with no actor
// verification and no grant check. For a question that belongs to a task with
// a ledger, the identity-verified question-disposition owner governs
// adjudication, so the unverified command must refuse rather than remain a
// bypass of it -- whether the task's dialogue is the input or the output.
func TestAdjudicateAnswerRefusesATaskGovernedQuestion(t *testing.T) {
	fixture := writeDialogueFixture(t)
	recorded, _, _, err := buildRecordAnswerOutput(recordAnswerOptions{
		Dialogue: fixture, QuestionID: "question.config_writer", Statement: "Component config owns config state.",
		Classification: repeatFlag{architecture.AnswerTypeIntentStatement}, AuthorRole: "project_architect",
		RecordedAt: "2026-07-13T12:30:00Z", GovernanceStatus: architecture.AnswerGovernanceRecorded, Format: "yaml",
	})
	if err != nil {
		t.Fatalf("buildRecordAnswerOutput: %v", err)
	}

	taskDir := filepath.Join(t.TempDir(), ".sensei", "tasks", "task.governed")
	if err := os.MkdirAll(filepath.Join(taskDir, "ledger"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "ledger", "HEAD.yaml"), []byte("head: x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	inTask := filepath.Join(taskDir, "convergence", "latest", "dialogue.yaml")
	if err := os.MkdirAll(filepath.Dir(inTask), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inTask, recorded, 0o644); err != nil {
		t.Fatal(err)
	}
	doc, err := architecture.LoadDialogueDocument(inTask)
	if err != nil {
		t.Fatal(err)
	}
	answerID := doc.Answers[0].ID

	t.Run("task_dialogue_input", func(t *testing.T) {
		code := runAdjudicateAnswer([]string{"--dialogue", inTask, "--answer", answerID,
			"--status", architecture.AnswerGovernanceAcceptedForQuestion, "--output", inTask})
		if code == 0 {
			t.Fatal("adjudicate-answer adjudicated a task-governed question with no verified identity or grant")
		}
		after, err := os.ReadFile(inTask)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(after, recorded) {
			t.Fatal("a refused adjudication rewrote the task dialogue")
		}
	})

	t.Run("task_dialogue_as_output_of_a_copy", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "dialogue.yaml")
		if err := os.WriteFile(outside, recorded, 0o644); err != nil {
			t.Fatal(err)
		}
		code := runAdjudicateAnswer([]string{"--dialogue", outside, "--answer", answerID,
			"--status", architecture.AnswerGovernanceAcceptedForQuestion, "--output", inTask})
		if code == 0 {
			t.Fatal("adjudicating a copy into the task dialogue bypassed the verified owner")
		}
		after, err := os.ReadFile(inTask)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(after, recorded) {
			t.Fatal("a refused adjudication rewrote the task dialogue")
		}
	})

	t.Run("offline_dialogue_unchanged_behavior", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "dialogue.yaml")
		if err := os.WriteFile(outside, recorded, 0o644); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(t.TempDir(), "adjudicated.yaml")
		code := runAdjudicateAnswer([]string{"--dialogue", outside, "--answer", answerID,
			"--status", architecture.AnswerGovernanceAcceptedForQuestion, "--output", out})
		if code != 0 {
			t.Fatalf("an offline dialogue outside any task must still adjudicate (exit %d)", code)
		}
	})
}
