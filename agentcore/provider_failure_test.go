package agentcore

import "testing"

func TestRequestIDIsKeptOnlyInAProviderForm(t *testing.T) {
	for id, want := range map[string]string{
		"":                                     "",
		"req_011CSHoEeqs5C35K2UUqR7Fy":         "req_011CSHoEeqs5C35K2UUqR7Fy",
		"req_9f8e7d6c5b4a39281706f5e4d3c2b1a0": "req_9f8e7d6c5b4a39281706f5e4d3c2b1a0",
		"3f2b8c1e-6d4a-4f0b-9a7e-1c2d3e4f5a6b": "3f2b8c1e-6d4a-4f0b-9a7e-1c2d3e4f5a6b",
		"sk-abcd1234efgh5678ijkl":              "other",
		"sk-ant-api03-abcd1234efgh5678":        "other",
		"move-the-billing-database":            "other",
		"req_move-the-billing-database-today":  "other",
		"req_secret":                           "other",
	} {
		failure, _ := ReadProviderFailure("p", 400, id, nil)
		if failure.RequestID != want {
			t.Errorf("request ID %q logged as %q, want %q", id, failure.RequestID, want)
		}
	}
}
