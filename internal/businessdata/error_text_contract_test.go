package businessdata

import "testing"

func TestErrorTextKeepsCorrelationSeparate(t *testing.T) {
	const queryID = "11111111-2222-3333-4444-555555555555"
	for _, code := range allCodes {
		err := WithQueryID(NewError(code), queryID)
		if err.Error() != string(code) || err.QueryID != queryID || CodeOf(err) != code {
			t.Fatalf("fixed error code or separate correlation field changed for %s", code)
		}
	}
}
