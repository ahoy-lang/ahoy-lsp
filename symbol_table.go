package main

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"ahoy"
)

// Symbol represents a symbol in the code (variable, function, type, etc.)
type Symbol struct {
	Name       string
	Kind       SymbolKind
	Type       string
	Line       int
	Column     int
	EndLine    int
	EndColumn  int
	File       string                  // Source file path for cross-file tracking
	Fields     map[string]*StructField // For struct types, stores fields and nested types
	FieldOrder []string                // Ordered list of field names for consistent display
	Parameters []ParameterInfo         // For functions, stores parameter information
	// Don't store Definition node or Scope to prevent memory leaks - AST can't be GC'd
}

// StructField represents a field in a struct (can be a regular field or nested type)
type StructField struct {
	Name         string
	Type         string
	Fields       map[string]*StructField // For nested types
	FieldOrder   []string                // Ordered list of field names for nested types
	DefaultValue string                  // String representation of default value
	IsStatic     bool                    // Static field (shared across instances)
	IsConst      bool                    // Const field (SCREAMING_SNAKE_CASE - immutable)
}

type SymbolKind int

const (
	SymbolKindVariable SymbolKind = iota
	SymbolKindFunction
	SymbolKindParameter
	SymbolKindEnum
	SymbolKindEnumValue
	SymbolKindStruct
	SymbolKindStructField
	SymbolKindConstant
	SymbolKindAlias     // Type alias
	SymbolKindCFunction // C function from imported header
	SymbolKindCEnum     // C enum from imported header
	SymbolKindCDefine   // C #define from imported header
	SymbolKindDistinct  // Distinct newtype (same layout as base, checked strictly)
)

// Scope represents a lexical scope
type Scope struct {
	Parent        *Scope
	Symbols       map[string]*Symbol
	Children      []*Scope
	childrenIndex []*Scope // sorted by StartLine; nil means unindexed
	StartLine     int
	EndLine       int
}

func NewScope(parent *Scope) *Scope {
	return &Scope{
		Parent:  parent,
		Symbols: make(map[string]*Symbol),
	}
}

func (s *Scope) AddSymbol(symbol *Symbol) {
	s.Symbols[symbol.Name] = symbol
	// Don't set symbol.Scope to avoid circular references
}

func (s *Scope) Lookup(name string) *Symbol {
	// Look in current scope
	if sym, ok := s.Symbols[name]; ok {
		return sym
	}
	// Look in parent scope
	if s.Parent != nil {
		return s.Parent.Lookup(name)
	}
	return nil
}

func (s *Scope) LookupLocal(name string) *Symbol {
	return s.Symbols[name]
}

// ResolveType resolves a type alias to its underlying type. The bool is kept
// for the historical union-type return and is now always false.
func (s *Scope) ResolveType(typeName string) (string, bool) {
	sym := s.Lookup(typeName)
	if sym == nil {
		return typeName, false
	}
	if sym.Kind == SymbolKindAlias {
		return s.ResolveType(sym.Type)
	}
	return typeName, false
}

// TypesCompatible checks if two types are compatible, resolving aliases
func (s *Scope) TypesCompatible(expected, actual string) bool {
	// Resolve both types
	expectedResolved, _ := s.ResolveType(expected)
	actualResolved, _ := s.ResolveType(actual)

	// Direct comparison of resolved types
	if expectedResolved == actualResolved || expected == actual || expectedResolved == actual {
		return true
	}

	// Case-insensitive comparison for C types (e.g., Vector2 vs vector2)
	// This allows flexibility in type naming while still catching real mismatches
	if strings.EqualFold(expectedResolved, actualResolved) ||
		strings.EqualFold(expected, actual) ||
		strings.EqualFold(expectedResolved, actual) {
		return true
	}

	return false
}

// SymbolTable manages all symbols in a document
type SymbolTable struct {
	GlobalScope     *Scope
	CurrentScope    *Scope
	AST             *ahoy.ASTNode       // Store AST root for function lookups
	Doc             *Document           // Store document for type inference
	InferredParams  map[string][]string // function name -> inferred parameter types
	InferredReturns map[string][]string // function name -> inferred return types
	FilePath        string              // File path this symbol table was built from

	// functionNodes indexes the AST's function declarations once. Type
	// inference used to rescan the whole tree for every call to a function
	// that had not been visited yet, which made building the table quadratic.
	functionNodes map[string]*ahoy.ASTNode

	// currentFunction is the function whose body is being walked. The code
	// generator emits constants declared in main at global scope, so their
	// symbols belong in GlobalScope rather than main's scope.
	currentFunction string
}

func NewSymbolTable() *SymbolTable {
	global := NewScope(nil)
	return &SymbolTable{
		GlobalScope:  global,
		CurrentScope: global,
	}
}

// Clear breaks circular references to help garbage collection
func (st *SymbolTable) Clear() {
	if st.GlobalScope != nil {
		st.clearScope(st.GlobalScope)
	}
	st.GlobalScope = nil
	st.CurrentScope = nil
}

func (st *SymbolTable) clearScope(scope *Scope) {
	if scope == nil {
		return
	}

	// Clear symbols map
	for k := range scope.Symbols {
		delete(scope.Symbols, k)
	}
	scope.Symbols = nil

	// Recursively clear children
	for _, child := range scope.Children {
		st.clearScope(child)
	}
	scope.Children = nil
	scope.Parent = nil
}

func (st *SymbolTable) EnterScope() {
	newScope := NewScope(st.CurrentScope)
	st.CurrentScope.Children = append(st.CurrentScope.Children, newScope)
	st.CurrentScope = newScope
}

func (st *SymbolTable) ExitScope() {
	if st.CurrentScope.Parent != nil {
		st.CurrentScope = st.CurrentScope.Parent
	}
}

func (st *SymbolTable) AddSymbol(symbol *Symbol) {
	st.CurrentScope.AddSymbol(symbol)
}

func (st *SymbolTable) Lookup(name string) *Symbol {
	return st.CurrentScope.Lookup(name)
}

// lookupAny finds a name in the current scope chain, then the global scope.
// It is for type inference while a function scope is current; unlike Lookup,
// it still works after ExitScope has returned CurrentScope to the global.
func (st *SymbolTable) lookupAny(name string) *Symbol {
	if st == nil {
		return nil
	}
	if st.CurrentScope != nil {
		if sym := st.CurrentScope.Lookup(name); sym != nil {
			return sym
		}
	}
	if st.GlobalScope != nil {
		return st.GlobalScope.Lookup(name)
	}
	return nil
}

// LookupAtPosition looks up a symbol by name at a specific position, considering scope
func (st *SymbolTable) LookupAtPosition(name string, line, column int) *Symbol {
	scope := st.findScopeAtPosition(st.GlobalScope, line)
	if debugEnabled {
		debugf("LookupAtPosition: Looking for '%s' at line %d, found scope: %v", name, line, scope != nil)
	}
	if scope != nil {
		if debugEnabled && scope != st.GlobalScope {
			debugf("LookupAtPosition: Using local scope (line %d-%d) with %d symbols", scope.StartLine, scope.EndLine, len(scope.Symbols))
			for symName := range scope.Symbols {
				debugf("  - Symbol in scope: %s", symName)
			}
		}
		result := scope.Lookup(name)
		if debugEnabled {
			debugf("LookupAtPosition: Symbol '%s' found in scope: %v", name, result != nil)
		}
		return result
	}
	if debugEnabled {
		debugf("LookupAtPosition: No scope found, checking global")
	}
	return st.GlobalScope.Lookup(name)
}

func (st *SymbolTable) indexScopeTree(scope *Scope) {
	if scope == nil {
		return
	}
	scope.childrenIndex = append([]*Scope(nil), scope.Children...)
	sort.SliceStable(scope.childrenIndex, func(i, j int) bool {
		if scope.childrenIndex[i].StartLine != scope.childrenIndex[j].StartLine {
			return scope.childrenIndex[i].StartLine < scope.childrenIndex[j].StartLine
		}
		return scope.childrenIndex[i].EndLine < scope.childrenIndex[j].EndLine
	})
	for _, child := range scope.Children {
		st.indexScopeTree(child)
	}
}

// findScopeAtPosition finds the innermost scope that contains the given position.
func (st *SymbolTable) findScopeAtPosition(scope *Scope, line int) *Scope {
	if scope == nil {
		return nil
	}

	// Choose the child with the greatest start line that contains the position.
	// Ranges can overlap: a function with an empty body has no line of its own
	// to end on, so its scope is left open to the end of the file (999999) and
	// a first-match walk handed every later position that empty scope.
	var best *Scope
	children := scope.childrenIndex
	if children == nil {
		// Hand-built scopes in tests/tools may not have been indexed yet.
		for _, child := range scope.Children {
			if child == nil || line < child.StartLine || (child.EndLine != 0 && line > child.EndLine) {
				continue
			}
			if best == nil || child.StartLine > best.StartLine {
				best = child
			}
		}
	} else {
		// Rightmost child whose start is at/before the requested line, then
		// walk backward only when overlapping ranges exclude that child.
		lo, hi := 0, len(children)
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if children[mid].StartLine <= line {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		for i := lo - 1; i >= 0; i-- {
			child := children[i]
			if child.EndLine != 0 && line > child.EndLine {
				continue
			}
			best = child
			break
		}
	}
	if best != nil {
		if inner := st.findScopeAtPosition(best, line); inner != nil {
			return inner
		}
		return best
	}

	// Return current scope if position is within it
	if line >= scope.StartLine && (scope.EndLine == 0 || line <= scope.EndLine) {
		return scope
	}

	return nil
}

// GetVisibleSymbols returns all symbols visible at the given position
func (st *SymbolTable) GetVisibleSymbols(line int) map[string]*Symbol {
	result := make(map[string]*Symbol)

	// Find the scope at this position
	scope := st.findScopeAtPosition(st.GlobalScope, line)
	if scope == nil {
		scope = st.GlobalScope
	}

	// Collect symbols from current scope and all parent scopes
	for scope != nil {
		for name, sym := range scope.Symbols {
			// Only add if not already present (inner scopes shadow outer scopes)
			if _, exists := result[name]; !exists {
				result[name] = sym
			}
		}
		scope = scope.Parent
	}

	return result
}

func (st *SymbolTable) FindSymbolAtPosition(line, column int) *Symbol {
	return st.findSymbolInScope(st.GlobalScope, line, column)
}

func (st *SymbolTable) findSymbolInScope(scope *Scope, line, column int) *Symbol {
	if scope == nil {
		return nil
	}

	// Check symbols in current scope
	for _, sym := range scope.Symbols {
		if sym.Line == line && sym.Column <= column && column < sym.Column+len(sym.Name) {
			return sym
		}
	}

	// Check child scopes (limit depth to prevent stack overflow)
	for _, child := range scope.Children {
		if child != nil && line >= child.StartLine && line <= child.EndLine {
			if sym := st.findSymbolInScope(child, line, column); sym != nil {
				return sym
			}
		}
	}

	return nil
}

// BuildSymbolTable walks the AST and builds the symbol table
func BuildSymbolTable(ast *ahoy.ASTNode, inferredParams ...map[string][]string) *SymbolTable {
	return BuildSymbolTableWithFile(ast, "", inferredParams...)
}

// BuildSymbolTableWithFile walks the AST and builds the symbol table, tracking file origin
func BuildSymbolTableWithFile(ast *ahoy.ASTNode, filePath string, inferredParams ...map[string][]string) *SymbolTable {
	if ast == nil {
		return NewSymbolTable()
	}

	st := NewSymbolTable()
	st.AST = ast           // Store AST for lookups
	st.FilePath = filePath // Store file path for symbols
	st.indexFunctionNodes(ast)

	// Store inferred parameter types if provided
	if len(inferredParams) > 0 {
		st.InferredParams = inferredParams[0]
	}

	st.walkNode(ast, 0)
	st.indexScopeTree(st.GlobalScope)
	return st
}

// indexFunctionNodes records every function declaration in the AST so type
// inference can find a function that has not been walked yet without rescanning
// the tree for each call expression.
func (st *SymbolTable) indexFunctionNodes(root *ahoy.ASTNode) {
	st.functionNodes = make(map[string]*ahoy.ASTNode)
	var walk func(*ahoy.ASTNode)
	walk = func(node *ahoy.ASTNode) {
		if node == nil {
			return
		}
		if node.Type == ahoy.NODE_FUNCTION && node.Value != "" {
			if _, exists := st.functionNodes[node.Value]; !exists {
				st.functionNodes[node.Value] = node
			}
		}
		for _, child := range node.Children {
			walk(child)
		}
	}
	walk(root)
}

// functionDeclaration returns the indexed declaration for name, falling back
// to a tree walk only if the table was constructed without an index.
func (st *SymbolTable) functionDeclaration(name string) *ahoy.ASTNode {
	if st.functionNodes != nil {
		return st.functionNodes[name]
	}
	return findFunctionDeclaration(st.AST, name)
}

func (st *SymbolTable) walkNode(node *ahoy.ASTNode, depth int) {
	if node == nil {
		return
	}

	// Prevent excessive recursion depth to avoid stack overflow and memory issues
	if depth > 1000 {
		debugf("WARNING: Maximum recursion depth reached at depth %d", depth)
		return
	}

	// Prevent cycles - check if we have too many children
	if len(node.Children) > 1000 {
		debugf("WARNING: Node has too many children: %d", len(node.Children))
		return
	}

	switch node.Type {
	case ahoy.NODE_PROGRAM:
		for _, child := range node.Children {
			st.walkNode(child, depth+1)
		}

	case ahoy.NODE_FUNCTION:
		// Add function to symbol table
		funcName := node.Value
		savedFunction := st.currentFunction
		st.currentFunction = funcName

		// Get return type - use InferredReturns if available, otherwise use node.DataType
		returnType := node.DataType
		if st.InferredReturns != nil {
			if inferredTypes, exists := st.InferredReturns[funcName]; exists && len(inferredTypes) > 0 {
				returnType = strings.Join(inferredTypes, ",")
			}
		}

		symbol := &Symbol{
			Name:       funcName,
			Kind:       SymbolKindFunction,
			Type:       returnType,
			Line:       node.Line,
			Column:     0,
			File:       st.FilePath, // Track which file this function is defined in
			Parameters: []ParameterInfo{},
		}

		// Collect parameters
		if len(node.Children) > 0 {
			params := node.Children[0]
			if params != nil && params.Type == ahoy.NODE_BLOCK {
				for _, paramNode := range params.Children {
					if paramNode.Type == ahoy.NODE_IDENTIFIER {
						symbol.Parameters = append(symbol.Parameters, ParameterInfo{
							Name:       paramNode.Value,
							Type:       paramNode.DataType,
							HasDefault: paramNode.DefaultValue != nil,
						})
					}
				}
			}
		}

		st.AddSymbol(symbol)

		// Enter function scope
		st.EnterScope()
		st.CurrentScope.StartLine = node.Line
		debugf("Entered function '%s' scope at line %d", funcName, node.Line)

		// Add parameters as symbols in function scope
		if len(node.Children) > 0 {
			params := node.Children[0]
			if params != nil && params.Type == ahoy.NODE_BLOCK {
				// Each parameter is a NODE_IDENTIFIER with Value=name and DataType=type
				for paramIdx, paramNode := range params.Children {
					if paramNode.Type == ahoy.NODE_IDENTIFIER {
						// Use function line for parameters since they're part of the function signature
						paramLine := node.Line
						if paramNode.Line > 0 {
							paramLine = paramNode.Line
						}

						// Get parameter type - use explicit type if provided, otherwise inferred
						paramType := paramNode.DataType
						if (paramType == "" || paramType == "generic" || paramType == "any") && st.InferredParams != nil {
							if inferredTypes, exists := st.InferredParams[funcName]; exists && paramIdx < len(inferredTypes) {
								inferredType := inferredTypes[paramIdx]
								if inferredType != "generic" && inferredType != "any" && inferredType != "" {
									paramType = inferredType
									debugf("Using inferred type '%s' for parameter '%s' in function '%s'", paramType, paramNode.Value, funcName)
								}
							}
						}

						paramSymbol := &Symbol{
							Name:   paramNode.Value,
							Kind:   SymbolKindParameter,
							Type:   paramType,
							Line:   paramLine,
							Column: paramNode.Column,
						}
						debugf("Adding parameter '%s' (type: %s) at line %d col %d to function scope", paramNode.Value, paramType, paramLine, paramNode.Column)
						st.AddSymbol(paramSymbol)
					}
				}
			}
		}

		// Walk function body
		if len(node.Children) > 1 {
			bodyNode := node.Children[1]
			st.walkNode(bodyNode, depth+1)

			// Set end line from body - don't rely on body node's line, use children
			if bodyNode != nil {
				endLine := findLastLine(bodyNode)
				if endLine == 0 || endLine < node.Line {
					// If body has no line numbers, set to a very large number
					// This ensures all lines in the function are included
					endLine = 999999
				}
				st.CurrentScope.EndLine = endLine
				debugf("Function '%s' scope EndLine set to %d", funcName, endLine)
			}
		}

		st.ExitScope()
		st.currentFunction = savedFunction

	case ahoy.NODE_VARIABLE_DECLARATION, ahoy.NODE_ASSIGNMENT:
		varName := node.Value
		varType := node.DataType

		// Try to infer type from value if not specified
		if varType == "" && len(node.Children) > 0 {
			varType = st.inferType(node.Children[0])
		}

		symbol := &Symbol{
			Name:   varName,
			Kind:   SymbolKindVariable,
			Type:   varType,
			Line:   node.Line,
			Column: 0,
		}

		// Extract object literal properties if the value is an object literal
		if len(node.Children) > 0 && node.Children[0].Type == ahoy.NODE_OBJECT_LITERAL {
			symbol.Fields = st.extractObjectLiteralFields(node.Children[0])
		}

		debugf("Adding variable '%s' (type: %s) to scope at line %d (scope lines: %d-%d)",
			varName, varType, node.Line, st.CurrentScope.StartLine, st.CurrentScope.EndLine)
		st.AddSymbol(symbol)

		// Walk the value expression
		if len(node.Children) > 0 {
			st.walkNode(node.Children[0], depth+1)
		}

	case ahoy.NODE_TUPLE_ASSIGNMENT:
		// Handle tuple assignments like: a, b: func|args|
		// Children[0] = leftSide (block with identifiers)
		// Children[1] = rightSide (block with function call or expressions)
		if len(node.Children) >= 2 {
			leftSide := node.Children[0]
			rightSide := node.Children[1]

			// Always register the variables on the left side
			// The parser will handle validation, so we just need to track them
			for _, leftChild := range leftSide.Children {
				if leftChild.Type == ahoy.NODE_IDENTIFIER {
					varName := leftChild.Value
					varType := "any" // Default type

					// Try to infer type from right side if it's a function call
					if len(rightSide.Children) == 1 && rightSide.Children[0].Type == ahoy.NODE_CALL {
						callNode := rightSide.Children[0]
						funcName := callNode.Value

						// First, check if we have pre-resolved return types
						var returnTypeStr string
						if st.InferredReturns != nil {
							if inferredTypes, exists := st.InferredReturns[funcName]; exists {
								returnTypeStr = strings.Join(inferredTypes, ",")
							}
						}

						// If not found in InferredReturns, look up function symbol
						if returnTypeStr == "" {
							funcSymbol := st.Lookup(funcName)
							if funcSymbol != nil {
								returnTypeStr = funcSymbol.Type

								// If function has infer/generic/any return type, try to infer it on the fly
								if returnTypeStr == "infer" || returnTypeStr == "" || returnTypeStr == "generic" || returnTypeStr == "any" {
									// Find the function node in the AST
									var funcNode *ahoy.ASTNode
									var findFunc func(*ahoy.ASTNode)
									findFunc = func(n *ahoy.ASTNode) {
										if n == nil {
											return
										}
										if n.Type == ahoy.NODE_FUNCTION && n.Value == funcName {
											funcNode = n
											return
										}
										for _, child := range n.Children {
											findFunc(child)
										}
									}
									if st.AST != nil {
										findFunc(st.AST)
									}

									// Infer argument types from the call
									var argTypes []string
									for _, arg := range callNode.Children {
										argType := inferExpressionType(arg, st.Doc)
										argTypes = append(argTypes, argType)
									}

									// Infer actual return types by tracing through function
									if funcNode != nil && st.Doc != nil {
										inferredTypes := inferFunctionReturnTypes(funcNode, argTypes, st.Doc)
										if len(inferredTypes) > 0 {
											returnTypeStr = strings.Join(inferredTypes, ",")
										}
									}
								}
							}
						}

						// Parse and assign return types
						if returnTypeStr != "" && returnTypeStr != "void" {
							returnTypes := strings.Split(returnTypeStr, ",")

							// Find which position this variable is at
							varIndex := -1
							for i, child := range leftSide.Children {
								if child == leftChild {
									varIndex = i
									break
								}
							}

							// Use the corresponding return type if available
							if varIndex >= 0 && varIndex < len(returnTypes) {
								varType = strings.TrimSpace(returnTypes[varIndex])
							}
						}
					}

					symbol := &Symbol{
						Name:   varName,
						Kind:   SymbolKindVariable,
						Type:   varType,
						Line:   leftChild.Line,
						Column: 0,
					}
					st.AddSymbol(symbol)
				}
			}

			// Walk right side to process the function call
			st.walkNode(rightSide, depth+1)
		}

	case ahoy.NODE_ALIAS_DECLARATION:
		aliasName := node.Value
		symbol := &Symbol{
			Name:   aliasName,
			Kind:   SymbolKindAlias,
			Type:   node.DataType, // The aliased type
			Line:   node.Line,
			Column: 0,
		}
		st.AddSymbol(symbol)

	case ahoy.NODE_DISTINCT_DECLARATION:
		distinctName := node.Value
		dsymbol := &Symbol{
			Name:   distinctName,
			Kind:   SymbolKindDistinct,
			Type:   node.DataType, // The base type
			Line:   node.Line,
			Column: 0,
		}
		st.AddSymbol(dsymbol)

	case ahoy.NODE_ENUM_DECLARATION:
		enumName := node.Value
		symbol := &Symbol{
			Name:   enumName,
			Kind:   SymbolKindEnum,
			Type:   "enum",
			Line:   node.Line,
			Column: 0,
			Fields: make(map[string]*StructField),
		}

		// Add enum values as symbols AND track as fields for completion
		nextAutoValue := 0
		for _, child := range node.Children {
			if child.Type == ahoy.NODE_IDENTIFIER {
				memberName := child.Value
				memberValue := child.DataType

				// Calculate actual value
				actualValue := ""
				if memberValue == "" {
					// Auto-increment value
					actualValue = fmt.Sprintf("%d", nextAutoValue)
					nextAutoValue++
				} else {
					// Custom value
					actualValue = memberValue
					// Try to parse for next auto value
					if val, err := strconv.Atoi(memberValue); err == nil {
						nextAutoValue = val + 1
					}
				}

				// Add as field for completion
				symbol.Fields[memberName] = &StructField{
					Name: memberName,
					Type: actualValue,
				}

				// Add as enum value symbol
				valueSymbol := &Symbol{
					Name:   memberName,
					Kind:   SymbolKindEnumValue,
					Type:   enumName,
					Line:   child.Line,
					Column: 0,
				}
				st.AddSymbol(valueSymbol)
			}
		}
		st.AddSymbol(symbol)

	case ahoy.NODE_STRUCT_DECLARATION:
		structName := node.Value
		symbol := &Symbol{
			Name:   structName,
			Kind:   SymbolKindStruct,
			Type:   "struct",
			Line:   node.Line,
			Column: 0,
			Fields: make(map[string]*StructField),
		}

		// Parse struct fields
		for _, child := range node.Children {
			if child.Type == ahoy.NODE_IDENTIFIER {
				// Regular field
				fieldName := child.Value
				fieldType := child.DataType
				defaultVal := ""
				if child.DefaultValue != nil {
					defaultVal = formatDefaultValue(child.DefaultValue)
				}
				symbol.Fields[fieldName] = &StructField{
					Name:         fieldName,
					Type:         fieldType,
					DefaultValue: defaultVal,
					IsStatic:     child.IsStatic,
					IsConst:      child.IsConst,
				}
				symbol.FieldOrder = append(symbol.FieldOrder, fieldName)
			} else if child.Type == ahoy.NODE_TYPE {
				// Nested type (e.g., "type smoke_particle:")
				typeName := child.Value
				nestedField := &StructField{
					Name:   typeName,
					Type:   structName + "." + typeName, // Full type name
					Fields: make(map[string]*StructField),
				}

				// Add fields from nested type
				for _, nestedChild := range child.Children {
					if nestedChild.Type == ahoy.NODE_IDENTIFIER {
						defaultVal := ""
						if nestedChild.DefaultValue != nil {
							defaultVal = formatDefaultValue(nestedChild.DefaultValue)
						}
						nestedField.Fields[nestedChild.Value] = &StructField{
							Name:         nestedChild.Value,
							Type:         nestedChild.DataType,
							DefaultValue: defaultVal,
							IsStatic:     nestedChild.IsStatic,
							IsConst:      nestedChild.IsConst,
						}
						nestedField.FieldOrder = append(nestedField.FieldOrder, nestedChild.Value)
					}
				}

				// Store the nested type as a field
				symbol.Fields[typeName] = nestedField
				symbol.FieldOrder = append(symbol.FieldOrder, typeName)

				// Also create a separate symbol for the nested type
				// First, copy parent struct's non-nested fields for inheritance
				inheritedFields := make(map[string]*StructField)
				var inheritedOrder []string

				// Track which fields the nested type overrides
				nestedFieldSet := make(map[string]bool)
				for _, nestedFieldName := range nestedField.FieldOrder {
					nestedFieldSet[nestedFieldName] = true
				}

				// Add parent fields that are NOT overridden by nested type
				for parentFieldName, parentField := range symbol.Fields {
					if parentField.Fields == nil && !nestedFieldSet[parentFieldName] {
						// Copy regular field from parent (not overridden)
						inheritedFields[parentFieldName] = &StructField{
							Name:         parentField.Name,
							Type:         parentField.Type,
							DefaultValue: parentField.DefaultValue,
							IsStatic:     parentField.IsStatic,
							IsConst:      parentField.IsConst,
						}
						inheritedOrder = append(inheritedOrder, parentFieldName)
					}
				}
				// Add nested type's own fields (these may override parent fields)
				for nestedFieldName, nestedFieldObj := range nestedField.Fields {
					inheritedFields[nestedFieldName] = nestedFieldObj
				}
				inheritedOrder = append(inheritedOrder, nestedField.FieldOrder...)

				nestedSymbol := &Symbol{
					Name:       structName + "." + typeName,
					Kind:       SymbolKindStruct,
					Type:       "struct",
					Line:       child.Line,
					Column:     0,
					Fields:     inheritedFields,
					FieldOrder: inheritedOrder,
				}
				st.AddSymbol(nestedSymbol)

				// ALSO add symbol with just the nested type name for easier lookup
				nestedSymbolShort := &Symbol{
					Name:       typeName,
					Kind:       SymbolKindStruct,
					Type:       "struct",
					Line:       child.Line,
					Column:     0,
					Fields:     inheritedFields,
					FieldOrder: inheritedOrder,
				}
				st.AddSymbol(nestedSymbolShort)
			}
		}

		st.AddSymbol(symbol)

	case ahoy.NODE_CONSTANT_DECLARATION:
		constName := node.Value
		constType := node.DataType

		if constType == "" && len(node.Children) > 0 {
			constType = st.inferType(node.Children[0])
		}

		symbol := &Symbol{
			Name:   constName,
			Kind:   SymbolKindConstant,
			Type:   constType,
			Line:   node.Line,
			Column: node.Column,
			File:   st.FilePath,
		}
		// A constant declared in main is emitted as a global constant, so every
		// function can reference it. Add it to the global scope so the
		// undeclared-identifier check agrees with the generated C.
		if st.currentFunction == "main" || st.currentFunction == "ahoy_main" {
			st.GlobalScope.AddSymbol(symbol)
		} else {
			st.AddSymbol(symbol)
		}

	case ahoy.NODE_IF_STATEMENT, ahoy.NODE_WHILE_LOOP, ahoy.NODE_FOR_LOOP,
		ahoy.NODE_FOR_RANGE_LOOP, ahoy.NODE_FOR_COUNT_LOOP,
		ahoy.NODE_FOR_IN_ARRAY_LOOP, ahoy.NODE_FOR_IN_DICT_LOOP:
		// Enter new scope for block
		st.EnterScope()
		st.CurrentScope.StartLine = node.Line

		// For loops with loop variables, add them to the scope
		switch node.Type {
		case ahoy.NODE_FOR_IN_ARRAY_LOOP:
			// loop element in array
			if len(node.Children) > 0 {
				loopVar := node.Children[0]
				if loopVar.Type == ahoy.NODE_IDENTIFIER {
					loopType := "any"
					if len(node.Children) > 1 {
						if collType := st.inferType(node.Children[1]); collType != "" {
							if elem := elementType(collType); elem != "" {
								loopType = elem
							}
						}
					}
					symbol := &Symbol{
						Name:   loopVar.Value,
						Kind:   SymbolKindVariable,
						Type:   loopType,
						Line:   loopVar.Line,
						Column: loopVar.Column,
					}
					debugf("Adding loop variable '%s' at line %d col %d", loopVar.Value, loopVar.Line, loopVar.Column)
					st.AddSymbol(symbol)
				}
			}

		case ahoy.NODE_FOR_IN_DICT_LOOP:
			// loop key,value in dict
			if len(node.Children) >= 2 {
				keyVar := node.Children[0]
				valueVar := node.Children[1]
				valType := "any"
				if len(node.Children) > 2 {
					if collType := st.inferType(node.Children[2]); collType != "" {
						if elem := elementType(collType); elem != "" {
							valType = elem
						}
					}
				}
				if keyVar.Type == ahoy.NODE_IDENTIFIER {
					symbol := &Symbol{
						Name:   keyVar.Value,
						Kind:   SymbolKindVariable,
						Type:   "string",
						Line:   keyVar.Line,
						Column: keyVar.Column,
					}
					debugf("Adding loop key variable '%s' at line %d col %d", keyVar.Value, keyVar.Line, keyVar.Column)
					st.AddSymbol(symbol)
				}
				if valueVar.Type == ahoy.NODE_IDENTIFIER {
					symbol := &Symbol{
						Name:   valueVar.Value,
						Kind:   SymbolKindVariable,
						Type:   valType,
						Line:   valueVar.Line,
						Column: valueVar.Column,
					}
					debugf("Adding loop value variable '%s' at line %d col %d", valueVar.Value, valueVar.Line, valueVar.Column)
					st.AddSymbol(symbol)
				}
			}

		case ahoy.NODE_FOR_RANGE_LOOP:
			// loop i:start to end OR loop i to end
			if len(node.Children) >= 4 && node.Children[0].Type == ahoy.NODE_IDENTIFIER {
				loopVar := node.Children[0]
				symbol := &Symbol{
					Name:   loopVar.Value,
					Kind:   SymbolKindVariable,
					Type:   "int",
					Line:   loopVar.Line,
					Column: loopVar.Column,
				}
				debugf("Adding range loop variable '%s' at line %d col %d", loopVar.Value, loopVar.Line, loopVar.Column)
				st.AddSymbol(symbol)
			}

		case ahoy.NODE_WHILE_LOOP:
			// loop i:start till condition OR loop i till condition
			if len(node.Children) >= 3 && node.Children[0].Type == ahoy.NODE_IDENTIFIER {
				loopVar := node.Children[0]
				symbol := &Symbol{
					Name:   loopVar.Value,
					Kind:   SymbolKindVariable,
					Type:   "int",
					Line:   loopVar.Line,
					Column: loopVar.Column,
				}
				debugf("Adding while loop variable '%s' at line %d col %d", loopVar.Value, loopVar.Line, loopVar.Column)
				st.AddSymbol(symbol)
			}

		case ahoy.NODE_FOR_COUNT_LOOP:
			// loop i:start: OR loop i do
			if len(node.Children) >= 2 && node.Children[0].Type == ahoy.NODE_IDENTIFIER {
				loopVar := node.Children[0]
				symbol := &Symbol{
					Name:   loopVar.Value,
					Kind:   SymbolKindVariable,
					Type:   "int",
					Line:   loopVar.Line,
					Column: loopVar.Column,
				}
				debugf("Adding count loop variable '%s' at line %d col %d", loopVar.Value, loopVar.Line, loopVar.Column)
				st.AddSymbol(symbol)
			}
		}

		// Walk children
		for _, child := range node.Children {
			st.walkNode(child, depth+1)
		}

		// Set the end line for this scope before exiting
		st.CurrentScope.EndLine = findLastLine(node)
		st.ExitScope()

	case ahoy.NODE_BLOCK:
		for _, child := range node.Children {
			st.walkNode(child, depth+1)
		}

	default:
		// Walk all children for other node types
		for _, child := range node.Children {
			st.walkNode(child, depth+1)
		}
	}
}

func formatDefaultValue(node *ahoy.ASTNode) string {
	if node == nil {
		return ""
	}

	switch node.Type {
	case ahoy.NODE_NUMBER:
		return node.Value
	case ahoy.NODE_STRING:
		return `"` + node.Value + `"`
	case ahoy.NODE_BOOLEAN:
		return node.Value
	case ahoy.NODE_OBJECT_LITERAL:
		// Format object literal as string
		if len(node.Children) == 2 && node.DataType == "vector2" {
			// Simple vector2: <x,y>
			return "<" + node.Children[0].Value + "," + node.Children[1].Value + ">"
		}
		// Full object literal
		result := "<"
		for i, prop := range node.Children {
			if i > 0 {
				result += ","
			}
			if prop.Type == ahoy.NODE_OBJECT_PROPERTY {
				result += prop.Value + ":"
				if len(prop.Children) > 0 {
					result += formatDefaultValue(prop.Children[0])
				}
			}
		}
		result += ">"
		return result
	default:
		return ""
	}
}

func (st *SymbolTable) inferType(node *ahoy.ASTNode) string {
	if node == nil {
		return ""
	}

	switch node.Type {
	case ahoy.NODE_NUMBER:
		if strings.Contains(node.Value, ".") {
			return "float"
		}
		return "int"
	case ahoy.NODE_STRING:
		return "string"
	case ahoy.NODE_BOOLEAN:
		return "bool"
	case ahoy.NODE_ARRAY_LITERAL:
		return "array"

	case ahoy.NODE_ARRAY_ACCESS:
		// Infer element type from the array variable's type (e.g.
		// array[Node] -> Node). A simple `xs[i]` stores the base name in
		// Value (the only child is the index); chained `xs[i][j]` keeps the
		// previous access in Children[0]. Older code always read Children[0],
		// so `fr: fresh[i]` became "unknown" instead of Node.
		arrType := ""
		if node.Value != "" {
			if sym := st.lookupAny(node.Value); sym != nil {
				arrType = sym.Type
			}
		} else if len(node.Children) > 0 {
			arrType = st.inferType(node.Children[0])
		}
		if strings.HasPrefix(arrType, "array[") && strings.HasSuffix(arrType, "]") {
			return strings.TrimSpace(arrType[len("array[") : len(arrType)-1])
		}
		if strings.HasPrefix(arrType, "array<") && strings.HasSuffix(arrType, ">") {
			return strings.TrimSpace(arrType[len("array<") : len(arrType)-1])
		}
		if strings.HasPrefix(arrType, "buffer[") && strings.HasSuffix(arrType, "]") {
			return strings.TrimSpace(arrType[len("buffer[") : len(arrType)-1])
		}
		if strings.HasPrefix(arrType, "dict[") && strings.HasSuffix(arrType, "]") {
			inner := arrType[len("dict[") : len(arrType)-1]
			if i := strings.LastIndex(inner, ","); i >= 0 {
				return strings.TrimSpace(inner[i+1:])
			}
		}
		return "unknown"
	case ahoy.NODE_DICT_LITERAL:
		// Check if this is a struct initialization by looking for type annotation
		if node.DataType != "" {
			return node.DataType
		}
		return "dict"
	case ahoy.NODE_OBJECT_LITERAL:
		// Check if it has a type (struct initialization) or explicit DataType
		if node.Value != "" {
			// Struct initialization: name : type<...>
			return node.Value
		}
		if node.DataType == "vector2" {
			return "vector2"
		}
		// Plain object literal
		return "object"
	case ahoy.NODE_IDENTIFIER:
		// Look up the identifier
		if sym := st.Lookup(node.Value); sym != nil {
			return sym.Type
		}
	case ahoy.NODE_CALL:
		// Try to look up function return type and actually infer it if needed
		funcName := node.Value
		if sym := st.Lookup(funcName); sym != nil {
			returnType := sym.Type

			debugf("DEBUG inferType: Function %s has return type: %s", funcName, returnType)

			// If function has infer/generic/any return type, actually infer it
			if returnType == "infer" || returnType == "" || returnType == "generic" || returnType == "any" || strings.Contains(returnType, "generic") || strings.Contains(returnType, "any") {
				debugf("DEBUG inferType: Need to infer for %s", funcName)

				// Find the function node in the AST
				funcNode := st.functionDeclaration(funcName)

				if funcNode != nil {
					debugf("DEBUG inferType: Found function node for %s", funcName)
				}

				// Infer argument types from the call
				var argTypes []string
				for _, arg := range node.Children {
					argType := inferExpressionType(arg, st.Doc)
					argTypes = append(argTypes, argType)
				}

				debugf("DEBUG inferType: Argument types: %v", argTypes)

				// Infer actual return types by tracing through function
				if funcNode != nil && st.Doc != nil {
					inferredTypes := inferFunctionReturnTypes(funcNode, argTypes, st.Doc)
					debugf("DEBUG inferType: Inferred types: %v", inferredTypes)
					if len(inferredTypes) > 0 {
						result := strings.Join(inferredTypes, ",")
						debugf("DEBUG inferType: Returning inferred type: %s", result)
						return result
					}
				}
			}

			debugf("DEBUG inferType: Returning original type: %s", returnType)
			return returnType
		}
		// The callee may be declared later in the file: walkNode visits
		// functions in source order, so it is not in the table yet. Read the
		// explicit return type straight from its declaration.
		if funcNode := st.functionDeclaration(funcName); funcNode != nil {
			return funcNode.DataType
		}
	}

	return ""
}

func (st *SymbolTable) GetStructFields(typeName string) map[string]*StructField {
	// First, check if this is a C struct from imported headers
	if st.Doc != nil && st.Doc.CHeaderGlobal != nil {
		if cStruct, exists := st.Doc.CHeaderGlobal.Structs[typeName]; exists {
			// Convert C struct fields to StructField map
			allFields := make(map[string]*StructField)
			for _, field := range cStruct.Fields {
				allFields[field.Name] = &StructField{
					Type: field.Type,
				}
			}
			return allFields
		}
	}

	// Look up the struct type in Ahoy symbol table
	sym := st.Lookup(typeName)
	if sym == nil || sym.Kind != SymbolKindStruct {
		return nil
	}

	// Return all fields from this struct and its parent
	allFields := make(map[string]*StructField)

	// Check if this is a nested type (contains a dot)
	if strings.Contains(typeName, ".") {
		// e.g., "particle.smoke_particle"
		parts := strings.Split(typeName, ".")
		if len(parts) == 2 {
			parentName := parts[0]
			childName := parts[1]

			// Get parent struct fields
			parentSym := st.Lookup(parentName)
			if parentSym != nil && parentSym.Kind == SymbolKindStruct {
				// Add parent fields
				for name, field := range parentSym.Fields {
					// Skip nested type declarations
					if !strings.Contains(field.Type, ".") {
						allFields[name] = field
					}
				}
			}

			// Get child type fields
			if childField, exists := parentSym.Fields[childName]; exists {
				for name, field := range childField.Fields {
					allFields[name] = field
				}
			}
		}
	} else {
		// Regular struct, return all fields
		for name, field := range sym.Fields {
			allFields[name] = field
		}
	}

	return allFields
}

// GetAllSymbols returns all symbols in the table (for outline/symbol list)
func (st *SymbolTable) GetAllSymbols() []*Symbol {
	symbols := []*Symbol{}
	st.collectSymbols(st.GlobalScope, &symbols)
	return symbols
}

func (st *SymbolTable) collectSymbols(scope *Scope, symbols *[]*Symbol) {
	if scope == nil {
		return
	}

	// Prevent memory exhaustion from too many symbols
	if len(*symbols) > 1000 {
		return
	}

	for _, sym := range scope.Symbols {
		*symbols = append(*symbols, sym)
		// Early exit if we have enough symbols
		if len(*symbols) > 1000 {
			return
		}
	}
	for _, child := range scope.Children {
		st.collectSymbols(child, symbols)
	}
}

// FindReferences finds all references to a symbol
func (st *SymbolTable) FindReferences(symbolName string, ast *ahoy.ASTNode) []Position {
	positions := []Position{}
	st.findReferencesInNode(ast, symbolName, &positions, 0)
	return positions
}

type Position struct {
	Line   int
	Column int
}

func (st *SymbolTable) findReferencesInNode(node *ahoy.ASTNode, name string, positions *[]Position, depth int) {
	if node == nil {
		return
	}

	// Prevent unbounded recursion and memory issues
	if depth > maxASTDepth {
		return
	}

	// Limit number of results to prevent memory exhaustion
	if len(*positions) > maxSymbolPositions {
		return
	}

	if node.Type == ahoy.NODE_IDENTIFIER && node.Value == name {
		*positions = append(*positions, Position{
			Line:   node.Line,
			Column: 0,
		})
		// Early exit if we have enough references
		if len(*positions) > maxSymbolPositions {
			return
		}
	}

	// Limit child iteration
	if len(node.Children) > 1000 {
		return
	}

	for _, child := range node.Children {
		st.findReferencesInNode(child, name, positions, depth+1)
	}
}

// extractObjectLiteralFields extracts properties from an object literal node
func (st *SymbolTable) extractObjectLiteralFields(node *ahoy.ASTNode) map[string]*StructField {
	if node == nil || node.Type != ahoy.NODE_OBJECT_LITERAL {
		return nil
	}

	fields := make(map[string]*StructField)

	// Iterate through object properties
	for _, prop := range node.Children {
		if prop.Type == ahoy.NODE_OBJECT_PROPERTY {
			fieldName := prop.Value
			fieldType := ""

			// Try to infer type from the property value
			if len(prop.Children) > 0 {
				fieldType = st.inferType(prop.Children[0])
			}

			fields[fieldName] = &StructField{
				Name: fieldName,
				Type: fieldType,
			}
		}
	}

	return fields
}

// findLastLine recursively finds the highest line number in a node tree
// findFunctionDeclaration returns the AST node of a named function, so callers
// can read its signature even before the symbol table has walked it.
func findFunctionDeclaration(root *ahoy.ASTNode, name string) *ahoy.ASTNode {
	if root == nil {
		return nil
	}
	if root.Type == ahoy.NODE_FUNCTION && root.Value == name {
		return root
	}
	for _, child := range root.Children {
		if found := findFunctionDeclaration(child, name); found != nil {
			return found
		}
	}
	return nil
}

func findLastLine(node *ahoy.ASTNode) int {
	if node == nil {
		return 0
	}

	maxLine := node.Line
	for _, child := range node.Children {
		childLine := findLastLine(child)
		if childLine > maxLine {
			maxLine = childLine
		}
	}

	return maxLine
}
