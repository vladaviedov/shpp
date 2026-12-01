/**
 * @file directive.go
 * @author Vladyslav Aviedov <vladaviedov at protonmail dot com>
 * @version 0.11.0
 * @date 2026
 * @license GPLv3.0
 * @brief Directive evaluation.
 */
package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
)

type DirectiveKind uint64

const (
	dNop DirectiveKind = iota
	dPathfrom
	dDefine
	dIf
	dElseif
	dElse
	dEndif
	dStyle
	dScript
	dIgnore
	dUrl
	dTemplate
	dCapture
	dInclude
	dDerive
	dPandoc
	dFetch
	dRun
	dManage
	dInterp
	dResolve
)

type DirectiveDescription struct {
	Kind         DirectiveKind
	RequiredArgs int
	OptionalArgs int
}

const ddUnlimited = -1

var directiveDict = map[string]DirectiveDescription{
	// General
	"nop":      {Kind: dNop, RequiredArgs: 0, OptionalArgs: ddUnlimited},
	"pathfrom": {Kind: dPathfrom, RequiredArgs: 1, OptionalArgs: 0},
	"define":   {Kind: dDefine, RequiredArgs: 2, OptionalArgs: 0},
	// Control flow
	"if":     {Kind: dIf, RequiredArgs: 2, OptionalArgs: 1},
	"elseif": {Kind: dElseif, RequiredArgs: 2, OptionalArgs: 1},
	"else":   {Kind: dElse, RequiredArgs: 0, OptionalArgs: 0},
	"endif":  {Kind: dEndif, RequiredArgs: 0, OptionalArgs: 0},
	// Preamble
	"style":    {Kind: dStyle, RequiredArgs: 1, OptionalArgs: 0},
	"script":   {Kind: dScript, RequiredArgs: 1, OptionalArgs: 1},
	"ignore":   {Kind: dIgnore, RequiredArgs: 0, OptionalArgs: 0},
	"url":      {Kind: dUrl, RequiredArgs: 1, OptionalArgs: 0},
	"template": {Kind: dTemplate, RequiredArgs: 1, OptionalArgs: 0},
	// Body
	"capture": {Kind: dCapture, RequiredArgs: 1, OptionalArgs: 1},
	"include": {Kind: dInclude, RequiredArgs: 1, OptionalArgs: 0},
	"derive":  {Kind: dDerive, RequiredArgs: 1, OptionalArgs: ddUnlimited},
	"pandoc":  {Kind: dPandoc, RequiredArgs: 1, OptionalArgs: 1},
	"fetch":   {Kind: dFetch, RequiredArgs: 1, OptionalArgs: 0},
	"run":     {Kind: dRun, RequiredArgs: 1, OptionalArgs: ddUnlimited},
	"manage":  {Kind: dManage, RequiredArgs: 1, OptionalArgs: 0},
	"interp":  {Kind: dInterp, RequiredArgs: 0, OptionalArgs: ddUnlimited},
	"resolve": {Kind: dResolve, RequiredArgs: 1, OptionalArgs: 0},
}

var inverseMap = map[DirectiveKind]string{
	// General
	dNop:      "nop",
	dPathfrom: "pathfrom",
	dDefine:   "define",
	// Control flow
	dIf:     "if",
	dElseif: "elseif",
	dElse:   "else",
	dEndif:  "endif",
	// Preamble
	dStyle:    "style",
	dScript:   "script",
	dIgnore:   "ignore",
	dUrl:      "url",
	dTemplate: "template",
	// Body
	dCapture: "capture",
	dInclude: "include",
	dDerive:  "derive",
	dPandoc:  "pandoc",
	dFetch:   "fetch",
	dRun:     "run",
	dManage:  "manage",
	dInterp:  "interp",
	dResolve: "resolve",
}

var scriptModifierMap = map[string]AssetKind{
	"defer": aScriptDefer,
	"async": aScriptAsync,
	"":      aScript,
}

var pathResolverMap = map[string]FilepathResolver{
	"normal": frNormal,
	"root":   frRoot,
	"parent": frParent,
}

type CompareOperator uint64

const (
	coStrEqual CompareOperator = iota
	coStrNotEqual
	coEqual
	coNotEqual
	coLess
	coLessOrEqual
	coGreater
	coGreaterOrEqual
)

var compareOpMap = map[string]CompareOperator{
	"streq":  coStrEqual,
	"strneq": coStrNotEqual,
	"eq":     coEqual,
	"neq":    coNotEqual,
	"ls":     coLess,
	"leq":    coLessOrEqual,
	"gr":     coGreater,
	"geq":    coGreaterOrEqual,
}

var stringOps = []CompareOperator{coStrEqual, coStrNotEqual}
var numberOps = []CompareOperator{coEqual, coNotEqual, coLess, coLessOrEqual, coGreater, coGreaterOrEqual}

type Directive struct {
	Kind      DirectiveKind
	Arguments []string
}

func evaluateDirective(tokenList []Token, state *State, isPreamble bool) error {
	directive, err := parseDirective(tokenList, state)
	if err != nil {
		return err
	}

	// Control flow comes first
	done, err := evalControlFlow(directive, state)
	if done {
		return err
	}
	if state.ConditionalDoNotEval {
		return nil
	}

	if isPreamble {
		err = evalInPreamble(directive, state)
	} else {
		err = evalInBody(directive, state)
	}

	// Capture management
	if state.CaptureTTL > 0 {
		state.CaptureTTL--

		if state.CaptureTTL == 0 {
			reader := state.Emitter.getIMReader()
			data, _ := io.ReadAll(reader)
			setVar(state, state.CaptureVar, string(data))
			state.Emitter.destroy()

			state.Emitter = state.CaptureBak
			state.Emitter.writeIM("<!-- CAPTURED -->")
		}
	}

	return err
}

func parseDirective(tokenList []Token, state *State) (*Directive, error) {
	directive := tokenList[0]
	arguments := tokenList[1:]

	// Dictionary lookup
	info, valid := directiveDict[directive.Data]
	if !valid {
		return nil, fmt.Errorf("syntax error: invalid directive '@%s'", directive.Data)
	}

	// Argument count checker
	minArgs := info.RequiredArgs
	maxArgs := info.RequiredArgs + info.OptionalArgs
	if len(arguments) < minArgs {
		return nil, fmt.Errorf("syntax error: too few arguments for '@%s' (%d min)", directive.Data, minArgs)
	}
	if len(arguments) > maxArgs && info.OptionalArgs != ddUnlimited {
		return nil, fmt.Errorf("syntax error: too many arguments for '@%s' (%d max)", directive.Data, maxArgs)
	}

	// Subsitute arguments
	processedArguments := make([]string, 0, len(arguments))
	for _, argument := range arguments {
		subbed, err := substituteArgument(argument.Data, state)
		if err != nil {
			return nil, err
		}

		processedArguments = append(processedArguments, subbed)
	}

	return &Directive{
		Kind:      info.Kind,
		Arguments: processedArguments,
	}, nil
}

func substituteArgument(argument string, state *State) (string, error) {
	reader := strings.NewReader(argument)
	var parsed strings.Builder

	for {
		c, _, err := reader.ReadRune()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}

		switch c {
		case '\\':
			next, _, err := reader.ReadRune()
			if err != nil {
				return "", err
			}

			if next == '{' || next == '}' {
				parsed.WriteRune(next)
			} else {
				parsed.WriteRune(c)
				reader.UnreadRune()
			}
		case '{':
			var ident strings.Builder
			for {
				c, _, err = reader.ReadRune()
				if err != nil {
					return "", err
				}

				if c == '}' {
					break
				}

				ident.WriteRune(c)
			}

			subVal, err := getVar(state, ident.String())
			if err != nil {
				return "", err
			}

			parsed.WriteString(subVal)
		default:
			parsed.WriteRune(c)
		}

	}

	return parsed.String(), nil
}

func evalInPreamble(directive *Directive, state *State) error {
	switch directive.Kind {
	case dNop:
	case dPathfrom:
		resolver, valid := pathResolverMap[directive.Arguments[0]]
		if !valid {
			return fmt.Errorf("syntax error: unknown filepath resolver: '%s'", directive.Arguments[0])
		}

		state.PathResolver = resolver
	case dDefine:
		key := directive.Arguments[0]
		value := directive.Arguments[1]

		if key[0] == '.' {
			return fmt.Errorf("syntax error: defining internal variable not allowed: '%s'", key)
		}

		err := setVar(state, key, value)
		if err != nil {
			return err
		}
	case dStyle:
		asset := createAsset(aStylesheet, state.FileDir, directive.Arguments[0], state.FileName, state.LineNum, state.TraceLength)
		state.Assets = append(state.Assets, asset)
	case dScript:
		modifier := ""
		if len(directive.Arguments) == 2 {
			modifier = directive.Arguments[1]
		}

		scriptKind, valid := scriptModifierMap[modifier]
		if !valid {
			return fmt.Errorf("syntax error: unknown @script modifier '%s'", modifier)
		}

		asset := createAsset(scriptKind, state.FileDir, directive.Arguments[0], state.FileName, state.LineNum, state.TraceLength)
		state.Assets = append(state.Assets, asset)
	case dIgnore:
		state.Ignored = true
	case dUrl:
		// Warn on multiple url changes
		if state.UrlChanged {
			fmt.Fprintf(os.Stderr, "warning: @url directive found multiple times\n")
		}

		state.PageURL = directive.Arguments[0]
		setVar(state, ".url", state.PageURL)
		state.UrlChanged = true
	case dTemplate:
		// Error on multiple template definitions
		if state.IsTemplate {
			return fmt.Errorf("syntax error: multiple @template directives found")
		}

		// Parse expected arg count
		expected, err := strconv.ParseUint(directive.Arguments[0], 10, 64)
		if err != nil {
			return fmt.Errorf("syntax error: @template argument must be a number")
		}

		// Check if argument count is valid
		if state.ArgCount != expected {
			return fmt.Errorf("syntax error: @template derived with incorrect argument count")
		}
	default:
		return fmt.Errorf("syntax error: '@%s' not allowed in preamble", inverseMap[directive.Kind])
	}

	return nil
}

func evalInBody(directive *Directive, state *State) error {
	switch directive.Kind {
	case dNop:
		return state.Emitter.writeIM("<!-- NOP -->")
	case dPathfrom:
		resolver, valid := pathResolverMap[directive.Arguments[0]]
		if !valid {
			return fmt.Errorf("syntax error: unknown filepath resolver: '%s'", directive.Arguments[0])
		}

		state.PathResolver = resolver
	case dDefine:
		key := directive.Arguments[0]
		value := directive.Arguments[1]

		if key[0] == '.' {
			return fmt.Errorf("syntax error: defining internal variables is not allowed: '%s'", key)
		}

		err := setVar(state, key, value)
		if err != nil {
			return err
		}
	case dCapture:
		key := directive.Arguments[0]
		if key[0] == '.' {
			return fmt.Errorf("syntax error: defining internal variables is not allowed: '%s'", key)
		}
		state.CaptureVar = key

		state.CaptureTrace = fmt.Sprintf("%s:%d", state.FileName, state.LineNum)
		if len(directive.Arguments) == 2 {
			ttl, err := strconv.ParseUint(directive.Arguments[1], 10, 64)
			if err != nil {
				return fmt.Errorf("syntax error: @capture TTL argument must be a number")
			}

			state.CaptureTTL = ttl + 1
		} else {
			state.CaptureTTL = 1 + 1
		}

		state.CaptureBak = state.Emitter
		state.Emitter = newEmitter(nil)
	case dInclude:
		fallthrough
	case dDerive:
		return includeCommon(directive.Arguments[0], state, directive.Arguments[1:])
	case dPandoc:
		format := ""
		if len(directive.Arguments) == 2 {
			format = directive.Arguments[1]
		}

		return includePandoc(directive.Arguments[0], format, state)
	case dFetch:
		if !opts.Network {
			fmt.Fprintf(os.Stderr, "warning: @fetch ignored (network is disabled)\n")
			break
		}

		resp, err := http.Get(directive.Arguments[0])
		if err != nil {
			return err
		}

		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("http response: %s", resp.Status)
		}

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}

		return state.Emitter.writeIM(string(body))
	case dRun:
		if !opts.ShellEscape {
			fmt.Fprintf(os.Stderr, "warning: @run ignored (shell escape is disabled)\n")
			break
		}

		result, err := runSystemCommand(strings.Join(directive.Arguments, " "))
		if err != nil {
			return err
		}

		return state.Emitter.writeIM(result)
	case dManage:
		if !opts.ShacInput {
			fmt.Fprintf(os.Stderr, "warning: @manage ignored (shac integration not enabled)\n")

			// Replace with just the argument
			return state.Emitter.writeIM(directive.Arguments[0])
		}

		asset := createAsset(aBinary, resolveFileDir(state), directive.Arguments[0], state.FileName, state.LineNum, state.TraceLength)
		state.Assets = append(state.Assets, asset)
		return state.Emitter.writeIM("@" + strconv.Itoa(len(state.Assets)-1) + "@")
	case dInterp:
		return state.Emitter.writeIM(strings.Join(directive.Arguments, " "))
	case dResolve:
		path := convertPath(directive.Arguments[0], resolveFileDir(state))
		return state.Emitter.writeIM(path)
	default:
		return fmt.Errorf("syntax error: '@%s' not allowed in body", inverseMap[directive.Kind])
	}

	return nil
}

func evalControlFlow(directive *Directive, state *State) (bool, error) {
	switch directive.Kind {
	case dIf:
		// Nested if in ignored block
		if state.ConditionalDoNotEval {
			state.ConditionalStack = append(state.ConditionalStack, Conditional{
				State:    csIgnore,
				Executed: true,
				Trace:    fmt.Sprintf("%s:%d", state.FileName, state.LineNum),
			})
			break
		}

		op := coStrEqual
		if len(directive.Arguments) == 3 {
			var valid bool

			op, valid = compareOpMap[directive.Arguments[2]]
			if !valid {
				return true, fmt.Errorf("syntax error: unrecognized compare operation '%s'", directive.Arguments[2])
			}
		}

		evalRes, err := evalCompareOp(directive.Arguments[0], directive.Arguments[1], op)
		if err != nil {
			return true, fmt.Errorf("comparison failed: %w", err)
		}

		state.ConditionalDoNotEval = !evalRes
		state.ConditionalStack = append(state.ConditionalStack, Conditional{
			State:    csIf,
			Executed: evalRes,
			Trace:    fmt.Sprintf("%s:%d", state.FileName, state.LineNum),
		})
	case dElseif:
		// Cannot enter else(if) from nowhere
		if len(state.ConditionalStack) == 0 {
			return true, fmt.Errorf("syntax error: unexpected @elseif")
		}

		frame := &state.ConditionalStack[len(state.ConditionalStack)-1]
		switch frame.State {
		case csIf: // OK
		case csElse:
			return true, fmt.Errorf("syntax error: unexpected @elseif")
		case csIgnore:
			return true, nil
		}

		// Already executed some block before - do not run
		if frame.Executed {
			state.ConditionalDoNotEval = true
			break
		}

		op := coStrEqual
		if len(directive.Arguments) == 3 {
			var valid bool

			op, valid = compareOpMap[directive.Arguments[2]]
			if !valid {
				return true, fmt.Errorf("syntax error: unrecognized compare operation '%s'", directive.Arguments[2])
			}
		}

		evalRes, err := evalCompareOp(directive.Arguments[0], directive.Arguments[1], op)
		if err != nil {
			return true, fmt.Errorf("comparison failed: %w", err)
		}

		state.ConditionalDoNotEval = !evalRes
		frame.Executed = evalRes
		// No need to append to stack
	case dElse:
		// Cannot enter else(if) from nowhere
		if len(state.ConditionalStack) == 0 {
			return true, fmt.Errorf("syntax error: unexpected @else")
		}

		frame := &state.ConditionalStack[len(state.ConditionalStack)-1]
		switch frame.State {
		case csIf: // OK
		case csElse:
			return true, fmt.Errorf("syntax error: unexpected @else")
		case csIgnore:
			return true, nil
		}

		// Already executed some block before - do not run
		frame.State = csElse
		state.ConditionalDoNotEval = frame.Executed
	case dEndif:
		// Need a conditional frame to kill
		if len(state.ConditionalStack) == 0 {
			return true, fmt.Errorf("syntax error: unexpected @endif")
		}

		state.ConditionalStack = state.ConditionalStack[:len(state.ConditionalStack)-1]

		// Make sure to reset do-not-eval on the last frame exit
		if len(state.ConditionalStack) == 0 {
			state.ConditionalDoNotEval = false
		}
	default:
		return false, nil
	}

	return true, nil
}

func includeCommon(filepath string, state *State, withArgs []string) error {
	absPath := convertPath(filepath, resolveFileDir(state))
	file, err := os.Open(absPath)
	if err != nil {
		return fmt.Errorf("failed to open source file: %w", err)
	}
	defer file.Close()

	// Create new state
	childState := &State{
		Assets:        state.Assets,
		PageURL:       state.PageURL,
		FileDir:       path.Dir(absPath),
		ArgCount:      uint64(len(withArgs)),
		ArgData:       withArgs,
		Vars:          state.Vars,
		Emitter:       state.Emitter,
		IsChild:       true,
		ParentFileDir: state.FileDir,
		PathResolver:  frNormal,
		FileName:      filepath,
		LineNum:       1,
		TraceLength:   state.TraceLength + 1,
	}

	// Add inclusion marker
	if opts.Marker {
		marker := fmt.Sprintf("<!-- START %s -->", filepath)
		state.Emitter.writeIM(marker)
	}

	// Process file
	err = processFileIM(file, childState)
	if err != nil {
		return err
	}

	// Add inclusion marker
	if opts.Marker {
		marker := fmt.Sprintf("<!-- END %s -->", filepath)
		state.Emitter.writeIM(marker)
	}

	// Copy assets from child
	for idx, asset := range childState.Assets {
		if asset.TraceLength == childState.TraceLength {
			childState.Assets[idx] = updateAssetTrace(asset, state.FileName, state.LineNum)
		}
	}

	state.Assets = childState.Assets
	return nil
}

func includePandoc(filepath string, modifier string, state *State) error {
	absPath := convertPath(filepath, resolveFileDir(state))
	inputFormat := modifier

	if !opts.ShellEscape {
		fmt.Fprintf(os.Stderr, "warning: @pandoc ignored (shell escape is disabled)\n")
		return nil
	}

	// Run pandoc logic
	pandocOut, err := pandocConvert(absPath, inputFormat)
	if err != nil {
		return err
	}
	defer os.Remove(pandocOut.Name())

	// Create new state
	childState := &State{
		Assets:        state.Assets,
		PageURL:       state.PageURL,
		FileDir:       path.Dir(absPath),
		Vars:          state.Vars,
		Emitter:       state.Emitter,
		IsChild:       true,
		ParentFileDir: state.FileDir,
		PathResolver:  frNormal,
		FileName:      filepath,
		LineNum:       1,
		TraceLength:   state.TraceLength + 1,
	}

	// Add inclusion marker
	if opts.Marker {
		marker := fmt.Sprintf("<!-- START %s -->", filepath)
		state.Emitter.writeIM(marker)
	}

	// Process file
	err = processFileIM(pandocOut, childState)
	if err != nil {
		return err
	}

	// Add inclusion marker
	if opts.Marker {
		marker := fmt.Sprintf("<!-- END %s -->", filepath)
		state.Emitter.writeIM(marker)
	}

	// Copy assets from child
	for idx, asset := range childState.Assets {
		if asset.TraceLength == childState.TraceLength {
			childState.Assets[idx] = updateAssetTrace(asset, state.FileName, state.LineNum)
		}
	}

	state.Assets = childState.Assets
	return nil
}

func resolveFileDir(state *State) string {
	switch state.PathResolver {
	case frNormal:
		return state.FileDir
	case frRoot:
		return opts.Root
	case frParent:
		if state.IsChild {
			return state.ParentFileDir
		} else {
			return state.FileDir
		}
	}

	panic("invalil file resolver state")
}

func evalCompareOp(a string, b string, co CompareOperator) (bool, error) {
	if slices.Contains(stringOps, co) {
		switch co {
		case coStrEqual:
			return a == b, nil
		case coStrNotEqual:
			return a != b, nil
		}
	} else if slices.Contains(numberOps, co) {
		an, err := strconv.ParseInt(a, 10, 64)
		if err != nil {
			return false, fmt.Errorf("comparison failed: cannot convert '%s' to a number", a)
		}

		bn, err := strconv.ParseInt(b, 10, 64)
		if err != nil {
			return false, fmt.Errorf("comparison failed: cannot convert '%s' to a number", b)
		}

		switch co {
		case coEqual:
			return an == bn, nil
		case coNotEqual:
			return an != bn, nil
		case coLess:
			return an < bn, nil
		case coLessOrEqual:
			return an <= bn, nil
		case coGreater:
			return an > bn, nil
		case coGreaterOrEqual:
			return an >= bn, nil
		}
	}

	panic("operator not implemented")
}
