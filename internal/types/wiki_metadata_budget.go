package types

import "errors"

type WikiMetadataReadBudgetError struct{}

func (*WikiMetadataReadBudgetError) Error() string   { return "wiki_read_validation_budget_exhausted" }
func (*WikiMetadataReadBudgetError) HTTPStatus() int { return 503 }

// Only a pure budget-error chain receives the new retryable503 mapping.
// Joined cancellation/DB/provider failures keep their original classification.
func WikiMetadataReadBudgetOnly(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !WikiMetadataReadBudgetOnly(cause) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return WikiMetadataReadBudgetOnly(wrapped.Unwrap())
	}
	var budget *WikiMetadataReadBudgetError
	return errors.As(err, &budget)
}
