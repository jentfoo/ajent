package agent

import (
	"github.com/jentfoo/ajent/llm/loop"
)

const (
	// InterruptedText is the result content for work abandoned by an interrupt,
	// tools that observe cancellation reuse it so the transcript reads consistently.
	InterruptedText = loop.InterruptedText
	// StepLimitText marks calls never run because the turn hit its step limit, a
	// clean cap, not an interrupt, and the transcript says which one happened.
	StepLimitText = loop.StepLimitText
	// interruptNotice is what the user sees when they interrupt: the transcript
	// fill stays neutral, since a cancel is not always theirs.
	interruptNotice = "interrupted by user"
)
