//go:build !darwin

package helps

import "context"

func (*DevinStructuredOutput) SetDiagnosticRequestContext(context.Context)        {}
func (*DevinStructuredOutput) captureJSONFailure(string, []DevinToolCall, string) {}
func safeDevinDiagnosticModel(string) string                                      { return "unknown" }

func (*DevinStructuredOutput) BeginWireObservation() {}
