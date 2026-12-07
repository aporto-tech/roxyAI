package helps

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	DevinStructuredOutputBufferLimit = 8 << 20
	devinSchemaMismatchReason        = "output does not match the requested schema"
	devinInvalidJSONReason           = "output is not one bounded, unambiguous JSON value"
	devinSchemaLimit                 = 64 << 10
	devinJSONLimit                   = 1 << 20
)

// DevinStructuredOutputContextKey carries the contract compiled before dispatch.
type DevinStructuredOutputContextKey struct{}

// DevinStructuredOutput validates complete visible output, independently of prompt guidance.
type DevinStructuredOutput struct {
	Instruction           string
	schema                *jsonschema.Schema
	tools                 map[string]bool
	allowJSONFence        bool
	allowJSONControls     bool
	controlTraceHash      string
	controlNormalizer     *DevinJSONControlNormalizer
	diagnosticRequestHash string
	diagnosticModel       string
	wireObservation       *devinWireObservation
	deepObservation       *devinDeepObservation
}

// DevinStructuredOutputError stops credential rotation after a charged invalid result.
type DevinStructuredOutputError struct {
	Output bool
	Reason string
}

func (e DevinStructuredOutputError) Error() string {
	message := "invalid response schema: " + e.Reason
	if e.Output {
		message = "structured output rejected: " + e.Reason
	}
	// Committed SSE responses retain their terminal status in the standard error
	// envelope so buffering gateways cannot mistake a charged failure for a retry.
	doc := ojson.NewDocString(`{"error":{"message":"","type":"invalid_request_error","code":0,"retryable":false}}`)
	_ = doc.Set("error.message", message)
	_ = doc.Set("error.code", e.StatusCode())
	return doc.String()
}
func (e DevinStructuredOutputError) StatusCode() int {
	if e.Output {
		return http.StatusUnprocessableEntity
	}
	return http.StatusBadRequest
}
func (DevinStructuredOutputError) IsRequestScoped() bool { return true }
func (DevinStructuredOutputError) IsRequestStop() bool   { return true }

// ParseDevinStructuredOutput accepts a bounded 2020-12 schema profile and
// validates JSON object mode on a channel opted in through the Flash guard.
func ParseDevinStructuredOutput(payload []byte, tools []DevinTool, headers ...http.Header) (*DevinStructuredOutput, error) {
	root := ojson.ParseBytes(payload)
	format := root.Get("response_format")
	if !format.Exists() {
		format = root.Get("text.format")
	}
	var instruction string
	switch format.Get("type").String() {
	case "json_object":
		if len(headers) != 1 || !DevinFlashGuardMatches(headers[0]) {
			return nil, nil
		}
		instruction = translatorcommon.BuildClaudeStructuredOutputInstruction(format)
		// An object-only schema reuses the bounded parser, early stream guard
		// and terminal checks without imposing any property constraints.
		format = ojson.Parse(`{"type":"json_schema","strict":true,"schema":{"type":"object"}}`)
	case "json_schema":
	default:
		return nil, nil
	}
	envelope := format
	if nested := format.Get("json_schema"); nested.Exists() {
		envelope = nested
	}
	if envelope.Get("strict").Type != ojson.True {
		return nil, nil
	}
	if _, err := parseDevinBoundedJSON([]byte(format.Raw), devinSchemaLimit+1024); err != nil {
		return nil, DevinStructuredOutputError{Reason: "format exceeds limits or is ambiguous JSON"}
	}
	schemaJSON := envelope.Get("schema")
	if !schemaJSON.IsObject() {
		return nil, DevinStructuredOutputError{Reason: "schema must be an object"}
	}
	doc, err := parseDevinBoundedJSON([]byte(schemaJSON.Raw), devinSchemaLimit)
	if err != nil {
		return nil, DevinStructuredOutputError{Reason: "schema exceeds limits or is ambiguous JSON"}
	}
	budget := 512
	if err = checkDevinSchema(doc, doc, nil, &budget); err != nil {
		return nil, DevinStructuredOutputError{Reason: err.Error()}
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.UseLoader(nil) // Defense in depth: never open a file or fetch a reference.
	c.AssertFormat()
	const resource = "urn:cliproxy:devin-output"
	if err = c.AddResource(resource, doc); err != nil {
		return nil, DevinStructuredOutputError{Reason: "schema resource is invalid"}
	}
	compiled, err := c.Compile(resource)
	if err != nil {
		return nil, DevinStructuredOutputError{Reason: "schema is invalid or unsupported"}
	}
	declared := make(map[string]bool, len(tools))
	for _, tool := range tools {
		declared[tool.Name] = true
	}
	if instruction == "" {
		instruction = translatorcommon.BuildClaudeStructuredOutputInstruction(format)
	}
	return &DevinStructuredOutput{
		Instruction: instruction,
		schema:      compiled,
		tools:       declared,
	}, nil
}

// Validate permits genuine tool-only turns and preserves explicit incomplete
// terminations without fabricating an object. Any visible text still must validate.
func (s *DevinStructuredOutput) Validate(content string, tools []DevinToolCall, finishReason string) error {
	return s.validate(content, tools, finishReason, nil)
}

func (s *DevinStructuredOutput) validate(content string, tools []DevinToolCall, finishReason string, guard *DevinJSONPrefixGuard) error {
	if s == nil {
		return nil
	}
	for _, tool := range tools {
		if !s.tools[tool.Name] {
			return DevinStructuredOutputError{Output: true, Reason: "undeclared tool call"}
		}
	}
	if len(tools) > 0 && strings.TrimSpace(content) == "" {
		return nil
	}
	if content == "" && (finishReason == "length" || finishReason == "content_filter") {
		return nil
	}
	// Only reuse a proof for this contract and the exact bounded original
	// value. Tool declarations, fence removal and surrounding bytes are still checked.
	if guard != nil && guard.contract == s && len(guard.verifiedRoot) != 0 && len(content) <= devinJSONLimit &&
		strings.Trim(content, " \t\r\n") == string(guard.verifiedRoot) {
		return nil
	}
	v, err := parseDevinBoundedJSON([]byte(content), devinJSONLimit)
	reason := devinSchemaMismatchReason
	if err != nil {
		reason = devinInvalidJSONReason
	} else {
		err = s.schema.Validate(v)
	}
	if err == nil {
		return nil
	}
	switch finishReason {
	case "length":
		reason = "output reached its length limit before schema validation succeeded"
	case "content_filter":
		reason = "output was filtered before schema validation succeeded"
	}
	return DevinStructuredOutputError{Output: true, Reason: reason}
}

// SetUpstreamModel uses the final wire UID, including any payload override.
func (s *DevinStructuredOutput) SetUpstreamModel(uid string, headers ...http.Header) {
	s.diagnosticModel = safeDevinDiagnosticModel(uid)
	switch uid {
	case "gemini-3-8-flash", "gemini-3-8-flash-low", "gemini-3-8-flash-medium", "gemini-3-8-flash-high":
		s.allowJSONFence = true
	case "gemini-3-5-flash", "gemini-3-5-flash-low", "gemini-3-5-flash-medium", "gemini-3-5-flash-high",
		"gemini-3-6-flash", "gemini-3-6-flash-low", "gemini-3-6-flash-medium", "gemini-3-6-flash-high",
		"gemini-3-7-flash", "gemini-3-7-flash-low", "gemini-3-7-flash-medium", "gemini-3-7-flash-high":
		// Extend the existing contract only on the gateway's opted-in channel.
		s.allowJSONFence = len(headers) == 1 && DevinFlashGuardMatches(headers[0])
	default:
		s.allowJSONFence = false
	}
	s.allowJSONControls = s.allowJSONFence && len(headers) == 1 && DevinFlashGuardMatches(headers[0])
}

// ValidatedTextRange returns the exact bytes safe to emit, keeping the original for audit.
func (s *DevinStructuredOutput) ValidatedTextRange(content string, tools []DevinToolCall, finishReason string) (start, end int, err error) {
	return s.ValidatedStreamTextRange(content, tools, finishReason, nil)
}

// ValidatedStreamTextRange performs the final validation, including late tool
// declarations and the full wrapper, after the provider stream has completed.
func (s *DevinStructuredOutput) ValidatedStreamTextRange(content string, tools []DevinToolCall, finishReason string, guard *DevinJSONPrefixGuard, original ...string) (start, end int, err error) {
	err = s.validate(content, tools, finishReason, guard)
	if err == nil {
		return 0, len(content), nil
	}
	defer func() {
		if err != nil {
			raw := content
			if len(original) != 0 {
				raw = original[0]
			}
			s.captureJSONFailure(raw, tools, finishReason)
		}
	}()
	if !s.allowJSONFence || finishReason != "" || len(tools) != 0 || len(content) > devinJSONLimit {
		return 0, 0, err
	}
	header, body, ok := strings.Cut(strings.TrimLeft(content, " \t\r\n"), "\n")
	header = strings.TrimRight(header, " \t\r")
	if !ok || (header != "```" && !strings.EqualFold(header, "```json")) {
		return 0, 0, err
	}
	inside, ok := strings.CutSuffix(strings.TrimRight(body, " \t\r\n"), "\n```")
	inside = strings.TrimSuffix(inside, "\r")
	if !ok || s.validate(inside, nil, "", guard) != nil {
		return 0, 0, err
	}
	start = len(content) - len(body)
	return start, start + len(inside), nil
}

func parseDevinBoundedJSON(data []byte, limit int) (any, error) {
	if len(data) > limit || !utf8.Valid(data) || !validDevinJSONUnicode(data) {
		return nil, fmt.Errorf("JSON size or UTF-8 limit")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	nodes := 8192
	v, err := readDevinJSONValue(d, 0, &nodes)
	if err != nil {
		return nil, err
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, fmt.Errorf("trailing JSON")
	}
	return v, nil
}

// Decoders replace unpaired surrogates, which could validate a different string
// from the one returned verbatim to a client. Reject that ambiguity first.
func validDevinJSONUnicode(data []byte) bool {
	for i := 0; i < len(data); i++ {
		if data[i] != '\\' {
			continue
		}
		i++
		if i >= len(data) || data[i] != 'u' {
			continue
		}
		if i+4 >= len(data) {
			return false
		}
		code, err := strconv.ParseUint(string(data[i+1:i+5]), 16, 16)
		if err != nil || code >= 0xDC00 && code <= 0xDFFF {
			return false
		}
		i += 4
		if code < 0xD800 || code > 0xDBFF {
			continue
		}
		if i+6 >= len(data) || data[i+1] != '\\' || data[i+2] != 'u' {
			return false
		}
		low, errLow := strconv.ParseUint(string(data[i+3:i+7]), 16, 16)
		if errLow != nil || low < 0xDC00 || low > 0xDFFF {
			return false
		}
		i += 6
	}
	return true
}

func readDevinJSONValue(d *json.Decoder, depth int, nodes *int) (any, error) {
	*nodes--
	if depth > 64 || *nodes < 0 {
		return nil, fmt.Errorf("JSON complexity limit")
	}
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	if n, ok := t.(json.Number); ok {
		literal := n.String()
		if len(literal) > 128 {
			return nil, fmt.Errorf("JSON number limit")
		}
		if i := strings.IndexAny(literal, "eE"); i >= 0 {
			exponent, errExponent := strconv.Atoi(literal[i+1:])
			if errExponent != nil || exponent < -1024 || exponent > 1024 {
				return nil, fmt.Errorf("JSON exponent limit")
			}
		}
		return n, nil
	}
	if t == json.Delim('{') {
		obj := map[string]any{}
		for d.More() {
			key, errKey := d.Token()
			if errKey != nil {
				return nil, errKey
			}
			name, ok := key.(string)
			if !ok {
				return nil, fmt.Errorf("invalid object key")
			}
			if _, exists := obj[name]; exists {
				return nil, fmt.Errorf("duplicate object key")
			}
			obj[name], err = readDevinJSONValue(d, depth+1, nodes)
			if err != nil {
				return nil, err
			}
		}
		_, err = d.Token()
		return obj, err
	}
	if t == json.Delim('[') {
		arr := []any{}
		for d.More() {
			v, errValue := readDevinJSONValue(d, depth+1, nodes)
			if errValue != nil {
				return nil, errValue
			}
			arr = append(arr, v)
		}
		_, err = d.Token()
		return arr, err
	}
	return t, nil
}

func checkDevinSchema(value, root any, refs []string, budget *int) error {
	*budget--
	if *budget < 0 || len(refs) > 16 {
		return fmt.Errorf("schema complexity limit")
	}
	if _, ok := value.(bool); ok {
		return nil
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("schema must contain objects or booleans")
	}
	for key, v := range obj {
		switch key {
		case "$schema":
			if v != "https://json-schema.org/draft/2020-12/schema" {
				return fmt.Errorf("only JSON Schema draft 2020-12 is supported")
			}
		case "$ref":
			ref, okRef := v.(string)
			if !okRef || !strings.HasPrefix(ref, "#/") {
				return fmt.Errorf("only acyclic local JSON Pointer references are supported")
			}
			for _, parent := range refs {
				if parent == ref {
					return fmt.Errorf("recursive schema references are unsupported")
				}
			}
			target := root
			for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
				part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
				mapping, okMap := target.(map[string]any)
				if !okMap {
					return fmt.Errorf("unresolved schema reference")
				}
				target = mapping[part]
			}
			if err := checkDevinSchema(target, root, append(refs, ref), budget); err != nil {
				return err
			}
		case "properties", "patternProperties", "$defs", "dependentSchemas":
			children, okChildren := v.(map[string]any)
			if !okChildren {
				return fmt.Errorf("invalid schema map")
			}
			for _, child := range children {
				if err := checkDevinSchema(child, root, refs, budget); err != nil {
					return err
				}
			}
		case "items", "contains", "additionalProperties", "propertyNames", "unevaluatedProperties", "unevaluatedItems", "not", "if", "then", "else":
			if err := checkDevinSchema(v, root, refs, budget); err != nil {
				return err
			}
		case "allOf", "anyOf", "oneOf", "prefixItems":
			children, okChildren := v.([]any)
			if !okChildren {
				return fmt.Errorf("invalid schema array")
			}
			for _, child := range children {
				if err := checkDevinSchema(child, root, refs, budget); err != nil {
					return err
				}
			}
		case "format":
			switch v {
			case "date-time", "date", "time", "duration", "email", "hostname", "ipv4", "ipv6", "uri", "uri-reference", "uri-template", "uuid", "json-pointer", "relative-json-pointer", "regex":
			default:
				return fmt.Errorf("unsupported schema format")
			}
		case "type", "enum", "const", "required", "dependentRequired", "minProperties", "maxProperties", "minItems", "maxItems", "uniqueItems", "minContains", "maxContains", "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf", "minLength", "maxLength", "pattern", "title", "description", "default", "examples", "readOnly", "writeOnly", "deprecated", "$comment":
		default:
			return fmt.Errorf("unsupported schema keyword")
		}
	}
	return nil
}
