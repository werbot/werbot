package policy

import (
	"github.com/cedar-policy/cedar-go"
	"github.com/google/uuid"
)

// ApprovalAutoAction is the action an auto-approval condition is evaluated for.
const ApprovalAutoAction = "approval.auto"

// ApprovalContextAttrs are the context attributes of auto-approval
// conditions with their Cedar types; modules give the values
// (sdk.PolicyContext).
var ApprovalContextAttrs = map[string]string{"risk": "Long"}

// conditionPolicy is the policy an auto-approval condition is evaluated as.
func conditionPolicy(cond string) []byte {
	return []byte("permit (principal, action, resource) when { " + cond + " };")
}

// EvalApprovalCondition reports whether cond holds for attrs: the condition
// policy decides ApprovalAutoAction for a nil-id user and resource without
// entities. Attributes of type int and int64 are Long, bool and string are
// themselves, others are skipped. Any error is false: a text that is not
// exactly one policy, and a condition that errors (Cedar never satisfies it).
func EvalApprovalCondition(cond string, attrs map[string]any) bool {
	list, err := cedar.NewPolicyListFromBytes("condition", conditionPolicy(cond))
	if err != nil || len(list) != 1 {
		return false
	}
	set := cedar.NewPolicySet()
	set.Add("condition", list[0])
	dec, _ := cedar.Authorize(set, cedar.EntityMap{}, cedar.Request{
		Principal: userUID(uuid.Nil),
		Action:    cedar.NewEntityUID("Werbot::Action", ApprovalAutoAction),
		Resource:  cedar.NewEntityUID("Werbot::Resource", cedar.String(uuid.Nil.String())),
		Context:   conditionContext(attrs),
	})
	return dec == cedar.Allow
}

// conditionContext is attrs as a Cedar record; values of other types are skipped.
func conditionContext(attrs map[string]any) cedar.Record {
	m := make(cedar.RecordMap, len(attrs))
	for k, v := range attrs {
		switch v := v.(type) {
		case int:
			m[cedar.String(k)] = cedar.Long(v)
		case int64:
			m[cedar.String(k)] = cedar.Long(v)
		case bool:
			m[cedar.String(k)] = cedar.Boolean(v)
		case string:
			m[cedar.String(k)] = cedar.String(v)
		}
	}
	return cedar.NewRecord(m)
}
