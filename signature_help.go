package main

import (
	"context"
	"encoding/json"
	"strings"

	"ahoy"
	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
)

func (s *Server) handleSignatureHelp(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.SignatureHelpParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		return reply(ctx, nil, nil)
	}
	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil || int(params.Position.Line) >= len(doc.Lines) {
		return reply(ctx, nil, nil)
	}
	line := doc.Lines[params.Position.Line]
	character := lspCharacterToByte(line, int(params.Position.Character), doc.PositionEncoding)
	callee, activeParameter, ok := activeCallAt(line, character)
	if !ok {
		return reply(ctx, nil, nil)
	}
	help := signatureHelpFor(doc, callee, int(params.Position.Line), character, activeParameter)
	if help == nil {
		return reply(ctx, nil, nil)
	}
	return reply(ctx, help, nil)
}

func activeCallAt(line string, cursor int) (string, int, bool) {
	if cursor > len(line) {
		cursor = len(line)
	}
	parenDepth, pipeDepth := 0, 0
	open := -1
	for i := cursor - 1; i >= 0; i-- {
		switch line[i] {
		case ')':
			parenDepth++
		case '(':
			if parenDepth == 0 {
				open = i
			} else {
				parenDepth--
			}
		case '|':
			if pipeDepth == 0 {
				open = i
			} else {
				pipeDepth--
			}
		}
		if open >= 0 {
			break
		}
	}
	if open < 0 {
		return "", 0, false
	}
	before := strings.TrimSpace(line[:open])
	if before == "" {
		return "", 0, false
	}
	// Keep the final identifier/member chain before the call opener.
	start := len(before)
	for start > 0 && isIdentTextChar(before[start-1]) {
		start--
	}
	if start == len(before) {
		return "", 0, false
	}
	for start > 0 && before[start-1] == '.' {
		start--
		for start > 0 && isIdentTextChar(before[start-1]) {
			start--
		}
	}
	callee := strings.TrimSpace(before[start:])
	active := 0
	depth := 0
	quote := byte(0)
	for i := open + 1; i < cursor; i++ {
		c := line[i]
		if quote != 0 {
			if c == '\\' {
				i++
			} else if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '(', '[', '{', '<':
			depth++
		case ')', ']', '}', '>':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				active++
			}
		}
	}
	return callee, active, true
}

func signatureHelpFor(doc *Document, callee string, line0, character int, active int) *protocol.SignatureHelp {
	label := ""
	paramLabels := []string{}
	resolver := doc.memberResolverSnapshot()
	if dot := strings.LastIndex(callee, "."); dot >= 0 {
		receiver, method := callee[:dot], callee[dot+1:]
		objectType := resolver.resolve(receiver, line0, character)
		if objectType == "" {
			objectType = inferTypeFromExpression(doc, receiver, line0)
		}
		if m, ok := resolver.methodInfo(objectType, method); ok {
			params := []string{}
			if m.sig != nil {
				for i, p := range m.sig.Parameters {
					if i == 0 && !m.info.Associated {
						continue
					}
					params = append(params, p.Name+":"+p.Type)
				}
			}
			label = method + "(" + strings.Join(params, ", ") + ")"
			paramLabels = params
		} else if namespace := receiver; doc.CHeaders[namespace] != nil {
			name := ahoy.PascalToSnake(method)
			for cName, fn := range doc.CHeaders[namespace].Functions {
				if ahoy.PascalToSnake(cName) != name {
					continue
				}
				params := make([]string, len(fn.Parameters))
				for i, p := range fn.Parameters {
					params[i] = p.Name + ":" + p.Type
				}
				label = name + "(" + strings.Join(params, ", ") + ") -> " + fn.ReturnType
				paramLabels = params
				break
			}
		}
	} else {
		sym := resolver.lookupSymbolAt(callee, line0, character)
		if sym == nil {
			sym = resolver.lookupGlobalSymbol(callee)
		}
		if sym != nil && sym.Kind == SymbolKindFunction {
			params := make([]string, len(sym.Parameters))
			for i, p := range sym.Parameters {
				params[i] = p.Name + ":" + p.Type
			}
			label = sym.Name + "(" + strings.Join(params, ", ") + ")"
			if sym.Type != "" && sym.Type != "void" {
				label += " -> " + sym.Type
			}
			paramLabels = params
		} else {
			loadStdlib()
			method, ok := stdlibMethod(callee)
			if !ok {
				method, ok = stdlibMethod("builtin." + callee)
			}
			if ok {
				paramLabels = splitSignatureParams(method.Params)
				label = callee + "(" + method.Params + ")"
				if method.ReturnType != "" {
					label += " -> " + method.ReturnType
				}
			}
		}
	}
	if label == "" {
		return nil
	}
	parameters := make([]protocol.ParameterInformation, len(paramLabels))
	for i, label := range paramLabels {
		parameters[i] = protocol.ParameterInformation{Label: label}
	}
	return &protocol.SignatureHelp{
		Signatures:      []protocol.SignatureInformation{{Label: label, Parameters: parameters}},
		ActiveParameter: uint32(active), ActiveSignature: 0,
	}
}

func splitSignatureParams(params string) []string {
	params = strings.TrimSpace(strings.Trim(params, "|"))
	if params == "" {
		return nil
	}
	depth := 0
	start := 0
	var out []string
	for i := 0; i < len(params); i++ {
		switch params[i] {
		case '<', '[', '(':
			depth++
		case '>', ']', ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(params[start:i]))
				start = i + 1
			}
		}
	}
	return append(out, strings.TrimSpace(params[start:]))
}
