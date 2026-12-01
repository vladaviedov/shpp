/**
 * @file process.go
 * @author Vladyslav Aviedov <vladaviedov at protonmail dot com>
 * @version 0.10.1
 * @date 2026
 * @license GPLv3.0
 * @brief Input file processing logic.
 */
package main

import (
	"fmt"
	"io"
	"strings"
)

type FilepathResolver uint64

const (
	frNormal FilepathResolver = iota
	frRoot
	frParent
)

type ConditionalState uint64

const (
	csIf ConditionalState = iota
	csElse
	csIgnore
)

type Conditional struct {
	State    ConditionalState
	Executed bool
	Trace    string
}

type State struct {
	PageURL  string
	Assets   []Asset
	Emitter  *Emitter
	ArgCount uint64
	ArgData  []string
	Vars     map[string]string

	FileDir       string
	ParentFileDir string
	PathResolver  FilepathResolver

	FileName    string
	LineNum     uint
	TraceLength uint

	IsChild    bool
	UrlChanged bool
	IsTemplate bool
	Ignored    bool

	CaptureTTL   uint64
	CaptureVar   string
	CaptureBak   *Emitter
	CaptureTrace string

	ConditionalStack     []Conditional
	ConditionalDoNotEval bool
}

func processFile(inStream io.Reader, outStream io.Writer, filename string, workingDir string) error {
	cutName, _ := strings.CutSuffix(filename, ".shpp")
	state := &State{
		PageURL:      cutName + ".html",
		FileDir:      workingDir,
		ArgCount:     0,
		ArgData:      nil,
		Emitter:      newEmitter(outStream),
		Vars:         make(map[string]string),
		PathResolver: frNormal,
		FileName:     filename,
		LineNum:      1,
		TraceLength:  0,
	}
	defer state.Emitter.destroy()

	// Preset system variables
	setVar(state, ".nl", "\n")
	setVar(state, ".ht", "\t")
	setVar(state, ".url", state.PageURL)

	err := processFileIM(inStream, state)
	if err != nil {
		return err
	}

	return writeOutput(state)
}

func processFileIM(stream io.Reader, state *State) error {
	lexer, err := newLexer(stream)
	if err != nil {
		return err
	}

	// Process preamble
	err = processPreamble(lexer, state)
	if err != nil {
		return err
	}
	if state.Ignored {
		return nil
	}

	// Process body
	err = processBody(lexer, state)
	if err != nil {
		return err
	}

	// Captures should not be active
	if state.CaptureTTL != 0 {
		return fmt.Errorf("%s \n\t-> syntax error: end-of-file during capture (ttl = %d)", state.CaptureTrace, state.CaptureTTL)
	}

	// Flow control should not be active
	if len(state.ConditionalStack) != 0 {
		var trace strings.Builder

		for idx, frame := range state.ConditionalStack {
			if frame.State == csIgnore {
				continue
			}

			if idx == 0 {
				fmt.Fprintf(&trace, "%s", frame.Trace)
			} else {
				fmt.Fprintf(&trace, "\n\t-> %s", frame.Trace)
			}
		}

		return fmt.Errorf("%s \n\t-> syntax error: end-of-file during flow control", trace.String())
	}

	return nil
}

func processPreamble(lexer *Lexer, state *State) error {
	token, err := lexer.nextToken()
	if err != nil {
		return fmt.Errorf("%s:%d \n\t-> %w", state.FileName, lexer.LineNumber, err)
	}

	var tokenList []Token
	for {
		switch token.Kind {
		case tDirectiveName:
			fallthrough
		case tDirectiveArgument:
			tokenList = append(tokenList, token)
		case tDirectiveEnd:
			state.LineNum = lexer.LineNumber
			err = evaluateDirective(tokenList, state, true)
			if err != nil {
				return fmt.Errorf("%s:%d \n\t-> %w", state.FileName, lexer.LineNumber-1, err)
			}
			tokenList = []Token{}
		case tPreambleEnd:
			return nil
		}

		// Short circuit if ignore flag is raised
		if state.Ignored {
			return nil
		}

		token, err = lexer.nextToken()
		if err != nil {
			return fmt.Errorf("%s:%d \n\t-> %w", state.FileName, lexer.LineNumber, err)
		}
	}
}

func processBody(lexer *Lexer, state *State) error {
	token, err := lexer.nextToken()
	if err != nil {
		return fmt.Errorf("%s:%d \n\t-> %w", state.FileName, lexer.LineNumber, err)
	}

	var tokenList []Token
	for {
		switch token.Kind {
		case tDirectiveName:
			fallthrough
		case tDirectiveArgument:
			tokenList = append(tokenList, token)
		case tDirectiveEnd:
			state.LineNum = lexer.LineNumber
			err = evaluateDirective(tokenList, state, false)
			if err != nil {
				return fmt.Errorf("%s:%d \n\t-> %w", state.FileName, lexer.LineNumber-1, err)
			}
			tokenList = []Token{}
		case tRaw:
			if state.CaptureTTL == 0 && !state.ConditionalDoNotEval {
				state.Emitter.writeIM(token.Data)
			}
		case tEOF:
			return nil
		}

		token, err = lexer.nextToken()
		if err != nil {
			return fmt.Errorf("%s:%d \n\t-> %w", state.FileName, lexer.LineNumber, err)
		}
	}
}

func writeOutput(state *State) error {
	if state.Ignored {
		// Shac needs a phony document
		if opts.ShacInput {
			return state.Emitter.writeOut("@ignore\n")
		}

		return nil
	}

	if opts.ShacInput {
		err := writeShacPreamble(state)
		if err != nil {
			return fmt.Errorf("%s \n\t-> %w", state.FileName, err)
		}
	}

	// Write doctype
	err := state.Emitter.writeOut("<!DOCTYPE html>")
	if err != nil {
		return fmt.Errorf("%s \n\t-> %w", state.FileName, err)
	}

	// Locate start of head
	err = findHead(state)
	if err != nil {
		return fmt.Errorf("%s \n\t-> %w", state.FileName, err)
	}

	// Insert stuff into head
	err = updateHead(state)
	if err != nil {
		return err
	}

	// Flush rest of file down
	err = state.Emitter.flushIM()
	if err != nil {
		return fmt.Errorf("%s \n\t-> %w", state.FileName, err)
	}

	return nil
}

func writeShacPreamble(state *State) error {
	err := state.Emitter.writeOut("@page " + state.PageURL + "\n")
	if err != nil {
		return err
	}

	for _, asset := range state.Assets {
		err = state.Emitter.writeOut("@asset " + asset.SourcePath + "\n")
		if err != nil {
			return err
		}
	}

	return state.Emitter.writeOut("@html\n")
}

func findHead(state *State) error {
	imReader := state.Emitter.getIMReader()

	// Find head
	target := "<head>"
	charsMatched := 0
	for {
		ch, err := imReader.ReadByte()
		if err == io.EOF {
			return fmt.Errorf("syntax error: no head")
		}
		if err != nil {
			return err
		}

		// Can send straight to output - no need to hold
		state.Emitter.writeOut(string(ch))

		// To lowercase
		if ch >= 'A' && ch <= 'Z' {
			ch += 0x20
		}

		if ch == target[charsMatched] {
			charsMatched++
		}
		if charsMatched == len(target) {
			// Found head
			break
		}
	}

	return nil
}
