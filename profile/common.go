package profile

import (
	"bytes"
	"fmt"
	"regexp"
	"time"
)

// Contains holds some fields that help us determine if we should match on some output.
type Contains struct {
	Contains        string `yaml:"contains"`
	ContainsPattern string `yaml:"containsPattern"`
	NotContains     string `yaml:"notContains"`

	// pattern is the compiled ContainsPattern, set when a profile is validated. Contains that
	// did not go through validation compiles the pattern on each find.
	pattern *regexp.Regexp
}

// Check if this Contains lives in b.
func (c *Contains) Check(b []byte) (bool, error) {
	loc, err := c.Find(b)

	return loc != nil, err
}

// Find returns the start and end offsets of the first match of this Contains in b, or nil when
// there is no match. A literal match is preferred over a pattern match, and a NotContains hit
// anywhere in b rejects the match.
func (c *Contains) Find(b []byte) ([]int, error) {
	if c.NotContains != "" && bytes.Contains(b, []byte(c.NotContains)) {
		return nil, nil
	}

	if c.Contains != "" {
		idx := bytes.Index(b, []byte(c.Contains))
		if idx >= 0 {
			return []int{idx, idx + len(c.Contains)}, nil
		}
	}

	if c.ContainsPattern != "" {
		if c.pattern == nil {
			p, err := regexp.Compile(c.ContainsPattern)
			if err != nil {
				return nil, err
			}

			return p.FindIndex(b), nil
		}

		return c.pattern.FindIndex(b), nil
	}

	return nil, nil
}

// StepType is a packaging/run step type enum-ish thing.
type StepType string

// enumerations of StepType.
const (
	StepTypePrompts   StepType = "prompts"
	StepTypeReadUntil StepType = "readUntil"
	StepTypeWrite     StepType = "write"
	StepTypeWait      StepType = "wait"
	StepTypeCapture   StepType = "capture"
)

// Step represents a step during a package/run process.
type Step struct {
	Type      StepType      `yaml:"type"`
	Prompts   StepPrompts   `yaml:"prompts"`
	ReadUntil StepReadUntil `yaml:"readUntil"`
	Write     StepWrite     `yaml:"write"`
	Wait      StepWait      `yaml:"wait"`
	Capture   StepCapture   `yaml:"capture"`
}

// StepPrompts is a step that lets us handle some prompt(s) from a device.
type StepPrompts struct {
	// something ParseDuration will accept, i.e. 5s, 1m, etc.
	Timeout string `yaml:"timeout"`
	// optional, otherwise we'll just start reading looking for things in the prompts slice
	InitialInput string   `yaml:"initialInput"`
	Prompts      []Prompt `yaml:"prompts"`
}

// Prompt defines how we match on a prompt and what we respond to it.
type Prompt struct {
	// Prompt name is optional, prompt index is used if name is not set
	Name     string   `yaml:"name"`
	Prompt   Contains `yaml:"prompt"`
	Response string   `yaml:"response"`
	// sendReturn defaults to true; set it to false to send the response without a return
	// character, for example to interrupt a boot countdown with a bare keystroke. A response
	// sent without a return is written as-is and its echo is not awaited.
	SendReturn *bool `yaml:"sendReturn"`
	// if marked hidden we wont read the inputs we send off the channel, use this for
	// passwords and the like
	Hidden    bool `yaml:"hidden"`
	Once      bool `yaml:"once"`
	Completes bool `yaml:"completes"`
	// DelayAfter pauses prompt processing after the response has been sent.
	DelayAfter *string `yaml:"delayAfter,omitempty"`
}

// DelayAfterDuration returns the optional, non-negative delay after a prompt response.
func (p *Prompt) DelayAfterDuration() (time.Duration, error) {
	if p.DelayAfter == nil {
		return 0, nil
	}

	d, err := time.ParseDuration(*p.DelayAfter)
	if err != nil {
		return 0, err
	}

	if d < 0 {
		return 0, fmt.Errorf("%q %w: must be non-negative", *p.DelayAfter, errInvalid)
	}

	return d, nil
}

// StepReadUntil defines how we read until some output on the terminal.
type StepReadUntil struct {
	// something ParseDuration will accept, i.e. 5s, 1m, etc.
	Timeout string   `yaml:"timeout"`
	Until   Contains `yaml:"until"`
}

// StepWrite holds things we want to write to the terminal during a package/run.
type StepWrite struct {
	// write this content. Content is rendered as a Go template, so it may reference named values
	// such as {{ .hostname }}, {{ .username }}, {{ .password }}, {{ .version }}, {{ .disk }},
	// {{ index .extraFiles 0 }}, or management values like {{ .mgmtIPv4Address }}. The
	// "containerlab" values (username/password/hostname) are only populated during the run process
	// since they are only passed when boxen is invoked from containerlab; disk, extraFiles, and
	// version are available for both packaging and run. See the README for the full list of values.
	Content string `yaml:"content"`
	// write content line-by-line from the file set here.
	ContentFromFile string `yaml:"contentFromFile"`
	// write content line-by-line from the default clab startup config file
	// (/config/startup-config.cfg), this should only be used in the "run" stage because the startup
	// config won't be present in the packaging stage.
	ContentFromStartupConfig bool `yaml:"contentFromStartupConfig"`

	// if marked hidden we wont read the inputs we send off the channel, use this for
	// passwords and the like
	Hidden bool `yaml:"hidden"`
	// sendReturn defaults to true; set it to false to write the content as-is in a single
	// write, without a return character and without waiting for an echo.
	SendReturn *bool `yaml:"sendReturn"`
}

// StepWait tells the agent to wait during a package/run.
type StepWait struct {
	// something ParseDuration will accept, i.e. 5s, 1m, etc.
	Duration string `yaml:"duration"`
}

// CaptureDecodeBase64 decodes captured output as (line wrapped) base64.
const CaptureDecodeBase64 = "base64"

// StepCapture sends a command and records its output. It is used by `run.saveProcess`: `boxen save`
// writes the output recorded by the save process to the node's startup config file.
type StepCapture struct {
	// something ParseDuration will accept, i.e. 5s, 1m, etc.
	Timeout string `yaml:"timeout"`
	// Command is rendered as a Go template, like write content, and sent as a single line.
	Command string `yaml:"command"`
	// if marked hidden we dont wait for the command to echo before sending return; the echo then
	// is part of the output, so set Start to skip past it
	Hidden bool `yaml:"hidden"`
	// Start optionally marks the beginning of the output: recording begins on the line after the
	// first match. Without it, recording begins right after the command.
	Start Contains `yaml:"start"`
	// End marks the end of the output: recording stops right before the first match, typically
	// the next prompt or a marker the command prints after its output.
	End Contains `yaml:"end"`
	// Decode optionally decodes the recorded output, "base64" is supported.
	Decode string `yaml:"decode"`
}
