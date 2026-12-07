//go:build !darwin

package helps

type devinDeepObservation struct{}

func (*DevinStructuredOutput) ObserveFinalDevinRequest([]byte) {}
func (*DevinStructuredOutput) BeginDeepObservation()           {}
func (*DevinStructuredOutput) ObserveDeepFrame(byte, []byte)   {}

func (*DevinStructuredOutput) CaptureStrictTerminalFailure(string) {}

func (*DevinStructuredOutput) CaptureEarlyJSONFailure(*DevinJSONPrefixGuard, int) {}
