package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"ahoy"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
)

// Semantic token kinds. Indices are positions in semanticTokenTypes below and
// must stay in sync with the legend advertised from initialize.
const (
	semKeyword = iota
	semFunction
	semVariable
	semParameter
	semString
	semNumber
	semOperator
	semComment
	semType
	semEnum
	semEnumMember
	semStruct
	semProperty
	semConstant
)

var semanticTokenTypes = []string{
	"keyword", "function", "variable", "parameter", "string", "number",
	"operator", "comment", "type", "enum", "enumMember", "struct",
	"property", "constant",
}

var semanticTokenModifiers = []string{"declaration", "definition", "readonly", "static"}

const (
	semModDeclaration = 1 << iota
	semModDefinition
	semModReadonly
	semModStatic
)

// semanticTokensProviderCapability is marshalled into initialize because the
// protocol package's SemanticTokensOptions is a TODO stub without fields.
func semanticTokensProviderCapability() map[string]interface{} {
	return map[string]interface{}{
		"legend": map[string]interface{}{
			"tokenTypes":     semanticTokenTypes,
			"tokenModifiers": semanticTokenModifiers,
		},
		"full":             true,
		"range":            true,
		"delta":            true,
		"workDoneProgress": false,
	}
}

func (s *Server) handleSemanticTokensFull(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.SemanticTokensParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		return reply(ctx, nil, err)
	}
	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil || doc.ModelVersion != doc.Version {
		return reply(ctx, protocol.SemanticTokens{Data: []uint32{}}, nil)
	}
	data := semanticTokensForDocument(doc)
	s.rememberSemanticResult(doc.semanticResultID, len(data)/5)
	return reply(ctx, protocol.SemanticTokens{Data: data, ResultID: doc.semanticResultID}, nil)
}

func (s *Server) handleSemanticTokensRange(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.SemanticTokensRangeParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		return reply(ctx, nil, err)
	}
	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil || doc.ModelVersion != doc.Version {
		return reply(ctx, protocol.SemanticTokens{Data: []uint32{}}, nil)
	}
	absolute := doc.semanticTokenSnapshot()
	filtered := make([]semanticToken, 0, len(absolute))
	for _, tok := range absolute {
		if int(params.Range.End.Line) < tok.line || (int(params.Range.End.Line) == tok.line && int(params.Range.End.Character) <= tok.column) {
			continue
		}
		if int(params.Range.Start.Line) > tok.line || (int(params.Range.Start.Line) == tok.line && int(params.Range.Start.Character) >= tok.column+tok.length) {
			continue
		}
		filtered = append(filtered, tok)
	}
	return reply(ctx, protocol.SemanticTokens{Data: encodeSemanticTokens(filtered)}, nil)
}

func (s *Server) handleSemanticTokensDelta(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params struct {
		TextDocument     protocol.TextDocumentIdentifier `json:"textDocument"`
		PreviousResultID string                          `json:"previousResultId"`
	}
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		return reply(ctx, nil, err)
	}
	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil || doc.ModelVersion != doc.Version {
		return reply(ctx, map[string]interface{}{"resultId": "", "edits": []interface{}{}}, nil)
	}
	data := semanticTokensForDocument(doc)
	currentID := doc.semanticResultID
	previousLength := s.semanticResultLength(params.PreviousResultID)
	edits := []map[string]interface{}{}
	if params.PreviousResultID != currentID {
		edit := map[string]interface{}{"start": 0, "data": data}
		if previousLength >= 0 {
			edit["deleteCount"] = previousLength
		}
		edits = append(edits, edit)
	}
	s.rememberSemanticResult(currentID, len(data)/5)
	return reply(ctx, map[string]interface{}{"resultId": currentID, "edits": edits}, nil)
}

func (s *Server) rememberSemanticResult(id string, count int) {
	if id == "" {
		return
	}
	s.semanticMu.Lock()
	if s.semanticHistory == nil {
		s.semanticHistory = make(map[string]int)
	}
	if len(s.semanticHistory) > 128 {
		for key := range s.semanticHistory {
			delete(s.semanticHistory, key)
			break
		}
	}
	s.semanticHistory[id] = count
	s.semanticMu.Unlock()
}

func (s *Server) semanticResultLength(id string) int {
	s.semanticMu.Lock()
	count, ok := s.semanticHistory[id]
	s.semanticMu.Unlock()
	if !ok {
		return -1
	}
	return count
}

type semanticToken struct {
	line      int
	column    int
	length    int
	kind      int
	modifiers int
}

func (doc *Document) semanticTokenSnapshot() []semanticToken {
	if doc == nil {
		return nil
	}
	doc.semanticOnce.Do(func() {
		tokens := doc.Tokens
		if tokens == nil {
			tokens = ahoy.Tokenize(doc.Content)
		}
		out := make([]semanticToken, 0, len(tokens))
		type tokenKey struct{ line, column int }
		seen := make(map[tokenKey]bool)
		for _, tok := range tokens {
			if tok.Value == "" || tok.Type == ahoy.TOKEN_EOF || tok.Type == ahoy.TOKEN_NEWLINE || tok.Type == ahoy.TOKEN_INDENT || tok.Type == ahoy.TOKEN_DEDENT {
				continue
			}
			kind, modifiers, ok := semanticKind(doc, tok)
			if !ok {
				continue
			}
			line := tok.Line - 1
			if line < 0 || line >= len(doc.Lines) {
				continue
			}
			byteColumn, byteLength := semanticSourceSpan(doc.Lines[line], tok)
			key := tokenKey{line, byteColumn}
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, semanticToken{
				line: line, column: byteOffsetToLSPCharacter(doc.Lines[line], byteColumn, doc.PositionEncoding),
				length: byteOffsetToLSPCharacter(doc.Lines[line], byteColumn+byteLength, doc.PositionEncoding) - byteOffsetToLSPCharacter(doc.Lines[line], byteColumn, doc.PositionEncoding),
				kind:   kind, modifiers: modifiers,
			})
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].line != out[j].line {
				return out[i].line < out[j].line
			}
			return out[i].column < out[j].column
		})
		doc.semanticAbs = out
		doc.semanticEncoded = encodeSemanticTokens(out)
		doc.semanticResultID = fmt.Sprintf("%d:%d", doc.Incarnation, doc.Version)
	})
	return doc.semanticAbs
}

func semanticSourceSpan(line string, tok ahoy.Token) (int, int) {
	// tokenizer columns are 1-based byte offsets into the full line.
	trimmed := strings.TrimLeft(line, " \t")
	indent := len(line) - len(trimmed)
	start := tok.Column - 1
	if start < 0 || start > len(line) {
		start = indent
	}
	switch tok.Type {
	case ahoy.TOKEN_STRING, ahoy.TOKEN_RAW_STRING:
		quote := byte('"')
		if tok.Type == ahoy.TOKEN_RAW_STRING {
			quote = '`'
		}
		if start < len(line) && line[start] == quote {
			for i := start + 1; i < len(line); i++ {
				if line[i] == '\\' && quote != '`' {
					i++
					continue
				}
				if line[i] == quote {
					return start, i - start + 1
				}
			}
		}
		return start, len(tok.Value)
	case ahoy.TOKEN_F_STRING:
		if start > 0 && line[start-1] == 'f' {
			start--
		}
		for i := start + 1; i < len(line); i++ {
			if line[i] == '\\' {
				i++
				continue
			}
			if line[i] == '"' {
				return start, i - start + 1
			}
		}
		return start, len(tok.Value)
	case ahoy.TOKEN_NUMBER:
		end := start
		for end < len(line) {
			c := line[end]
			if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') || c == '_' || c == '.' || c == 'x' || c == 'X' || c == 'b' || c == 'B' || c == 'o' || c == 'O' {
				end++
				continue
			}
			break
		}
		if end > start {
			return start, end - start
		}
	}
	end := start
	for end < len(line) && isWordChar(rune(line[end])) {
		end++
	}
	if end > start {
		return start, end - start
	}
	return start, len(tok.Value)
}

func semanticTokensForDocument(doc *Document) []uint32 {
	if doc == nil {
		return []uint32{}
	}
	doc.semanticTokenSnapshot()
	return doc.semanticEncoded
}

func encodeSemanticTokens(tokens []semanticToken) []uint32 {
	data := make([]uint32, 0, len(tokens)*5)
	prevLine, prevCol := 0, 0
	for _, tok := range tokens {
		deltaLine := tok.line - prevLine
		deltaCol := tok.column
		if deltaLine == 0 {
			deltaCol -= prevCol
		}
		data = append(data, uint32(deltaLine), uint32(deltaCol), uint32(tok.length), uint32(tok.kind), uint32(tok.modifiers))
		prevLine, prevCol = tok.line, tok.column
	}
	return data
}

func semanticKind(doc *Document, tok ahoy.Token) (int, int, bool) {
	if isKeywordToken(tok.Type) {
		return semKeyword, 0, true
	}
	if isTypeToken(tok.Type) {
		return semType, 0, true
	}
	if isOperatorToken(tok.Type) {
		return semOperator, 0, true
	}
	switch tok.Type {
	case ahoy.TOKEN_STRING, ahoy.TOKEN_RAW_STRING, ahoy.TOKEN_F_STRING, ahoy.TOKEN_CHAR:
		return semString, 0, true
	case ahoy.TOKEN_NUMBER:
		return semNumber, 0, true
	case ahoy.TOKEN_TRUE, ahoy.TOKEN_FALSE, ahoy.TOKEN_NULL:
		return semKeyword, 0, true
	case ahoy.TOKEN_QUESTION:
		// '?' introduces comments; it is also a legacy loop-counter marker,
		// but highlighting it as a comment is the dominant use.
		return semComment, 0, true
	case ahoy.TOKEN_IDENTIFIER:
		return semanticIdentifierKind(doc, tok)
	case ahoy.TOKEN_DOUBLE_COLON, ahoy.TOKEN_STATIC:
		return semKeyword, semModStatic, true
	default:
		return 0, 0, false
	}
}

func semanticIdentifierKind(doc *Document, tok ahoy.Token) (int, int, bool) {
	var sym *Symbol
	if doc.SymbolTable != nil {
		sym = doc.SymbolTable.LookupAtPosition(tok.Value, tok.Line, tok.Column)
	}
	if sym == nil && doc.PackageSymbols != nil {
		sym = doc.PackageSymbols.LookupAtPosition(tok.Value, tok.Line, tok.Column)
	}
	if sym == nil {
		return 0, 0, false
	}
	switch sym.Kind {
	case SymbolKindFunction, SymbolKindCFunction:
		return semFunction, 0, true
	case SymbolKindParameter:
		return semParameter, 0, true
	case SymbolKindEnum:
		return semEnum, 0, true
	case SymbolKindEnumValue, SymbolKindCDefine:
		return semEnumMember, semModReadonly, true
	case SymbolKindStruct:
		return semStruct, 0, true
	case SymbolKindStructField:
		return semProperty, 0, true
	case SymbolKindConstant:
		return semConstant, semModReadonly, true
	case SymbolKindAlias, SymbolKindDistinct, SymbolKindCEnum:
		return semType, 0, true
	case SymbolKindVariable:
		return semVariable, 0, true
	default:
		return 0, 0, false
	}
}

func isKeywordToken(t ahoy.TokenType) bool {
	switch t {
	case ahoy.TOKEN_ASSIGN, ahoy.TOKEN_IS, ahoy.TOKEN_NOT, ahoy.TOKEN_OR, ahoy.TOKEN_AND,
		ahoy.TOKEN_THEN, ahoy.TOKEN_ON, ahoy.TOKEN_IF, ahoy.TOKEN_GUARD, ahoy.TOKEN_ELSE,
		ahoy.TOKEN_ELIF, ahoy.TOKEN_SWITCH, ahoy.TOKEN_LOOP, ahoy.TOKEN_IN, ahoy.TOKEN_TO,
		ahoy.TOKEN_WHILE, ahoy.TOKEN_UNTIL, ahoy.TOKEN_FUNC, ahoy.TOKEN_FN, ahoy.TOKEN_RETURN,
		ahoy.TOKEN_IMPORT, ahoy.TOKEN_PROGRAM, ahoy.TOKEN_WHEN, ahoy.TOKEN_AHOY,
		ahoy.TOKEN_PRINT, ahoy.TOKEN_LOG, ahoy.TOKEN_PANIC, ahoy.TOKEN_ENUM, ahoy.TOKEN_SUM,
		ahoy.TOKEN_STRUCT, ahoy.TOKEN_ALIAS, ahoy.TOKEN_DISTINCT, ahoy.TOKEN_CONTRACT,
		ahoy.TOKEN_DO, ahoy.TOKEN_HALT, ahoy.TOKEN_NEXT, ahoy.TOKEN_GOTO, ahoy.TOKEN_LABEL,
		ahoy.TOKEN_ASSERT, ahoy.TOKEN_DEFER, ahoy.TOKEN_WALRUS, ahoy.TOKEN_INFER,
		ahoy.TOKEN_VOID, ahoy.TOKEN_ANY_TYPE, ahoy.TOKEN_END, ahoy.TOKEN_AT, ahoy.TOKEN_UNSAFE:
		return true
	default:
		return false
	}
}

func isTypeToken(t ahoy.TokenType) bool {
	switch t {
	case ahoy.TOKEN_INT_TYPE, ahoy.TOKEN_FLOAT_TYPE, ahoy.TOKEN_STRING_TYPE,
		ahoy.TOKEN_CHAR_TYPE, ahoy.TOKEN_BOOL_TYPE, ahoy.TOKEN_DICT_TYPE,
		ahoy.TOKEN_ARRAY_TYPE, ahoy.TOKEN_TYPE:
		return true
	default:
		return false
	}
}

func isOperatorToken(t ahoy.TokenType) bool {
	switch t {
	case ahoy.TOKEN_PLUS, ahoy.TOKEN_MINUS, ahoy.TOKEN_MULTIPLY, ahoy.TOKEN_DIVIDE,
		ahoy.TOKEN_MODULO, ahoy.TOKEN_POWER, ahoy.TOKEN_BAND, ahoy.TOKEN_BOR,
		ahoy.TOKEN_BXOR, ahoy.TOKEN_BNOT, ahoy.TOKEN_SHL, ahoy.TOKEN_SHR,
		ahoy.TOKEN_LESS, ahoy.TOKEN_GREATER, ahoy.TOKEN_LESS_EQUAL,
		ahoy.TOKEN_GREATER_EQUAL, ahoy.TOKEN_PIPE, ahoy.TOKEN_DOT,
		ahoy.TOKEN_PLUS_ASSIGN, ahoy.TOKEN_MINUS_ASSIGN, ahoy.TOKEN_MULTIPLY_ASSIGN,
		ahoy.TOKEN_DIVIDE_ASSIGN, ahoy.TOKEN_MODULO_ASSIGN, ahoy.TOKEN_EQUALS,
		ahoy.TOKEN_TERNARY, ahoy.TOKEN_CARET, ahoy.TOKEN_AMPERSAND, ahoy.TOKEN_HASH:
		return true
	default:
		return false
	}
}
