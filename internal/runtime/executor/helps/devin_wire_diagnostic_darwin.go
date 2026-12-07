package helps

import (
	"crypto/sha256"
)

// No text, identifiers, protobuf bytes or content digests are exported from observation.
type devinWireDiagnostic struct {
	Adjacency        string                 `json:"adjacency"`
	Scope            string                 `json:"scope"`
	Coverage         string                 `json:"coverage"`
	Unknown          string                 `json:"unknown,omitempty"`
	Attribution      string                 `json:"attribution"`
	Messages         int                    `json:"messages"`
	Compressed       int                    `json:"compressed"`
	TextMessages     int                    `json:"text_messages"`
	TextFields       int                    `json:"text_fields"`
	EmptyFields      int                    `json:"empty_fields"`
	TextBytes        int                    `json:"text_bytes"`
	AccumulatedBytes int                    `json:"accumulated_bytes"`
	Compared         bool                   `json:"compared"`
	Equal            bool                   `json:"equal"`
	EOS              bool                   `json:"eos"`
	EqualMessages    int                    `json:"equal_messages"`
	PrefixMessages   int                    `json:"prefix_messages"`
	Incoming         *devinJSONParseProfile `json:"incoming,omitempty"`
	DedupValid       *bool                  `json:"dedup_schema_valid,omitempty"`
	DesnapshotValid  *bool                  `json:"desnapshot_schema_valid,omitempty"`
}

func (s *DevinStructuredOutput) BeginWireObservation() {
	if s == nil || !s.allowJSONFence || devinJSONDiagnosticDirectory == "" {
		return
	}
	s.wireObservation = &devinWireObservation{digest: sha256.New()}
}

func (s *DevinStructuredOutput) wireDiagnostic() *devinWireDiagnostic {
	if s == nil || s.wireObservation == nil {
		return nil
	}
	o := s.wireObservation
	p := &devinWireDiagnostic{
		Adjacency: "nonempty_field3_messages", Scope: "connect_field3_after_decompression", Coverage: "unknown", Attribution: "unknown",
		Messages: o.messages, Compressed: o.compressed, TextMessages: o.textMessages, TextFields: o.textFields, EmptyFields: o.emptyFields,
		TextBytes: o.textBytes, AccumulatedBytes: o.accumulatedBytes, Compared: o.compared, Equal: o.equal, EOS: o.sawEOS,
		EqualMessages: o.equalMessages, PrefixMessages: o.prefixMessages, Unknown: o.unknown,
	}
	if p.Unknown == "" {
		switch {
		case !o.sawEOS:
			p.Unknown = "missing_eos"
		case !o.compared:
			p.Unknown = "not_compared"
		case o.textFields == 0:
			p.Unknown = "missing_text"
		case o.textBytes == 0:
			p.Unknown = "empty_text"
		}
	}
	if p.Unknown != "" {
		return p
	}
	p.Coverage = "complete"
	incoming := s.jsonParseProfile(string(o.reference))
	p.Incoming = &incoming
	if o.equalMessages > 0 {
		valid := s.Validate(string(o.deduplicated), nil, "") == nil
		p.DedupValid = &valid
	}
	if o.prefixMessages > 0 {
		valid := s.Validate(string(o.desnapshotted), nil, "") == nil
		p.DesnapshotValid = &valid
	}
	if !o.equal {
		p.Attribution = "local_accumulation_mismatch"
		return p
	}
	switch incoming.Class {
	case "valid_json", "schema_mismatch":
		p.Attribution = "incoming_json_valid"
		return p
	case "syntax":
		p.Attribution = "incoming_incremental_json_invalid"
	case "truncated":
		p.Attribution = "incoming_json_incomplete"
	case "invalid_utf8", "invalid_unicode_escape":
		p.Attribution = "incoming_json_encoding_invalid"
	case "duplicate_key", "depth_limit", "node_limit", "number_limit", "exponent_limit", "size_limit":
		p.Attribution = "incoming_json_policy_rejected"
	case "trailing_data":
		p.Attribution = "incoming_multiple_or_trailing_values"
	default:
		return p
	}
	if p.DedupValid != nil && *p.DedupValid || p.DesnapshotValid != nil && *p.DesnapshotValid {
		// A valid hypothetical reconstruction is evidence for an interpretation,
		// never permission to remove an identical or cumulative-looking message.
		p.Attribution = "incoming_overlap_hypothesis"
	}
	return p
}
