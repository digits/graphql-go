package graphql_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/graph-gophers/graphql-go"
)

type stringEncodedInt int32

func (stringEncodedInt) ImplementsGraphQLType(name string) bool { return name == "Int" }
func (v *stringEncodedInt) UnmarshalGraphQL(input any) error {
	s, ok := input.(string)
	if !ok {
		return fmt.Errorf("expected a decimal string")
	}
	n, err := strconv.ParseInt(s, 10, 32)
	*v = stringEncodedInt(n)
	return err
}

type customIntResolver struct{ calls atomic.Int32 }

func (r *customIntResolver) Nested(args struct {
	Input struct {
		Options struct {
			Periods stringEncodedInt
			Count   *int32
		}
	}
}) int32 {
	r.calls.Add(1)
	return int32(args.Input.Options.Periods)
}

func (r *customIntResolver) Custom(args struct{ Value stringEncodedInt }) int32 {
	r.calls.Add(1)
	return int32(args.Value)
}

func (r *customIntResolver) Plain(args struct{ Value int32 }) int32 {
	r.calls.Add(1)
	return args.Value
}

func (r *customIntResolver) List(args struct{ Values []stringEncodedInt }) int32 {
	r.calls.Add(1)
	return int32(args.Values[0])
}

func (r *customIntResolver) Groups(args struct {
	Values [][]struct {
		Periods stringEncodedInt
		Count   *int32
	}
}) int32 {
	r.calls.Add(1)
	return int32(args.Values[0][0].Periods)
}

func (r *customIntResolver) Watch(args struct{ Value stringEncodedInt }) <-chan int32 {
	r.calls.Add(1)
	ch := make(chan int32, 1)
	ch <- int32(args.Value)
	close(ch)
	return ch
}

const scalarVariableSchema = `
	input Config { options: Options! }
	input Options { periods: Int!, count: Int }
	type Query {
		nested(input: Config!): Int!
		custom(value: Int!): Int!
		plain(value: Int!): Int!
		list(values: [Int!]!): Int!
		groups(values: [[Options!]!]!): Int!
	}
	type Subscription { watch(value: Int!): Int! }
`

func TestCustomScalarVariables(t *testing.T) {
	r := new(customIntResolver)
	s := graphql.MustParseSchema(scalarVariableSchema, r)
	for _, tc := range []struct {
		name, query string
		value       any
		valid       bool
	}{
		{"nested", `query($v: Config!) { result: nested(input: $v) }`, map[string]any{"options": map[string]any{"periods": "6"}}, true},
		{"direct", `query($v: Int!) { result: custom(value: $v) }`, "6", true},
		{"custom binding in named fragment", `query($v: Int!) { ...F } fragment F on Query { result: custom(value: $v) }`, "6", true},
		{"list", `query($v: [Int!]!) { result: list(values: $v) }`, []any{"6"}, true},
		{"singleton list", `query($v: [Int!]!) { result: list(values: $v) }`, "6", true},
		{"invalid list element", `query($v: [Int!]!) { list(values: $v) plain(value: 2) }`, []any{"6", "oops"}, false},
		{"nested list of objects", `query($v: [[Options!]!]!) { result: groups(values: $v) }`, []any{[]any{map[string]any{"periods": "6"}}}, true},
		{"cached sibling bindings", `query($v: [[Options!]!]!) { result: groups(values: $v) }`, []any{[]any{
			map[string]any{"periods": "6", "count": 6},
			map[string]any{"periods": "6", "count": "6"},
		}}, false},
		{"nested singleton list of objects", `query($v: [[Options!]!]!) { result: groups(values: $v) }`, map[string]any{"periods": "6"}, true},
		{"inside list literal", `query($v: Int!) { result: list(values: [$v]) }`, "6", true},
		{"inside literal", `query($v: Int!) { result: nested(input: {options: {periods: $v}}) }`, "6", true},
		{"decoder rejects string", `query($v: Int!) { custom(value: $v) plain(value: 2) }`, "oops", false},
		{"decoder rejects integer", `query($v: Int!) { custom(value: $v) plain(value: 2) }`, int32(6), false},
		{"mixed", `query($v: Int!) { custom(value: $v) ...F } fragment F on Query { plain(value: $v) }`, "6", false},
		{"subscription", `subscription($v: Int!) { result: watch(value: $v) }`, "6", true},
		{"invalid subscription", `subscription($v: Int!) { result: watch(value: $v) }`, "oops", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vars := map[string]any{"v": tc.value}
			r.calls.Store(0)
			check := func(resp *graphql.Response) {
				t.Helper()
				if tc.valid {
					if len(resp.Errors) != 0 || string(resp.Data) != `{"result":6}` || r.calls.Load() != 1 {
						t.Errorf("data %s, errors %v, resolver calls %d", resp.Data, resp.Errors, r.calls.Load())
					}
				} else if len(resp.Errors) == 0 || resp.Errors[0].Rule != "VariablesOfCorrectType" || r.calls.Load() != 0 {
					t.Errorf("expected variable validation error before execution, got %v and %d calls", resp.Errors, r.calls.Load())
				}
			}
			if !strings.HasPrefix(tc.query, "subscription") {
				check(s.Exec(context.Background(), tc.query, "", vars))
			}
			if errs := s.ValidateWithVariables(tc.query, vars); (len(errs) == 0) != tc.valid {
				t.Errorf("ValidateWithVariables returned %v", errs)
			}
			r.calls.Store(0)
			ch, err := s.Subscribe(context.Background(), tc.query, "", vars)
			if err != nil {
				t.Fatal(err)
			}
			check((<-ch).(*graphql.Response))
		})
	}
}

type plainScalarClone struct{ customIntResolver }

func (r *plainScalarClone) Custom(args struct{ Value int32 }) int32 { return r.Plain(args) }

func TestClonedScalarVariableBinding(t *testing.T) {
	s := graphql.MustParseSchema(scalarVariableSchema, new(customIntResolver))
	r := new(plainScalarClone)
	clone := s.MustClone(r)
	const q = `query($v: Int!) { custom(value: $v) }`
	vars := map[string]any{"v": "6"}
	if errs := clone.ValidateWithVariables(q, vars); len(errs) != 1 {
		t.Fatalf("clone validation: %v", errs)
	}
	if resp := clone.Exec(context.Background(), q, "", vars); len(resp.Errors) != 1 || r.calls.Load() != 0 {
		t.Fatalf("clone execution: %+v", resp)
	}
	if errs := s.ValidateWithVariables(q, vars); len(errs) != 0 {
		t.Fatalf("original validation: %v", errs)
	}
}

type stringEncodedLong int64

func (stringEncodedLong) ImplementsGraphQLType(name string) bool { return name == "Long" }

func (v *stringEncodedLong) UnmarshalGraphQL(input any) error {
	s, ok := input.(string)
	if !ok {
		return fmt.Errorf("expected a decimal string, got %T", input)
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return err
	}
	*v = stringEncodedLong(n)
	return nil
}

type longVariableResolver struct{}

func (*longVariableResolver) Echo(args struct{ Value stringEncodedLong }) stringEncodedLong {
	return args.Value
}

func TestStringEncodedLongVariable(t *testing.T) {
	s := graphql.MustParseSchema(`scalar Long
		type Query { echo(value: Long!): Long! }`, new(longVariableResolver))
	resp := s.Exec(context.Background(), `query($v: Long!) { echo(value: $v) }`, "",
		map[string]any{"v": "9223372036854775807"})
	if len(resp.Errors) != 0 || string(resp.Data) != `{"echo":9223372036854775807}` {
		t.Fatalf("data %s, errors %v", resp.Data, resp.Errors)
	}
}

// An operation name scopes runtime bindings even when operations declare the
// same variable name and GraphQL type.
func TestScalarVariableBindingByOperation(t *testing.T) {
	r := new(customIntResolver)
	s := graphql.MustParseSchema(scalarVariableSchema, r)
	const document = `
		query Custom($v: Int!) { result: custom(value: $v) }
		query Plain($v: Int!) { result: plain(value: $v) }
	`
	vars := map[string]any{"v": "6"}
	for _, name := range []string{"Custom", "Plain"} {
		r.calls.Store(0)
		resp := s.Exec(context.Background(), document, name, vars)
		if name == "Custom" {
			if len(resp.Errors) != 0 || string(resp.Data) != `{"result":6}` || r.calls.Load() != 1 {
				t.Fatalf("custom binding: data %s, errors %v, calls %d", resp.Data, resp.Errors, r.calls.Load())
			}
		} else if len(resp.Errors) != 1 || resp.Errors[0].Rule != "VariablesOfCorrectType" || r.calls.Load() != 0 {
			t.Fatalf("plain binding: errors %v, calls %d", resp.Errors, r.calls.Load())
		}
	}
}

func TestCustomScalarVariableErrorLimit(t *testing.T) {
	r := new(customIntResolver)
	s := graphql.MustParseSchema(scalarVariableSchema, r)
	values := make([]any, 100)
	for i := range values {
		values[i] = "6"
	}
	const q = `query($v: [Int!]!) { list(values: $v) }`
	vars := map[string]any{"v": values}
	if errs := s.ValidateWithVariables(q, vars); len(errs) != 0 {
		t.Fatalf("accepted strings counted toward the error limit: %v", errs)
	}
	for i := range values {
		values[i] = "invalid"
	}
	resp := s.Exec(context.Background(), q, "", vars)
	if len(resp.Errors) != 21 || resp.Errors[20].Rule != "MaxVariableValidationErrors" || r.calls.Load() != 0 {
		t.Fatalf("expected capped variable errors before execution, got %v and %d calls", resp.Errors, r.calls.Load())
	}
}
