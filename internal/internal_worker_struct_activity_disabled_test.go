//go:build temporalnostructactivities

package internal

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

const testStructActivitiesEnabled = false

func TestStructActivityRegistrationDisabled(t *testing.T) {
	cases := []struct {
		name string
		fn   func(r *registry)
	}{
		{
			name: "RegisterActivity with struct pointer",
			fn:   func(r *registry) { r.RegisterActivity(&testActivityStruct{}) },
		},
		{
			name: "RegisterActivityWithOptions with struct pointer",
			fn: func(r *registry) {
				r.RegisterActivityWithOptions(&testActivityStructWithFns{}, RegisterActivityOptions{
					Name:                       "Prefix_",
					SkipInvalidStructFunctions: true,
				})
			},
		},
		{
			name: "RegisterActivity with typed nil struct pointer",
			fn:   func(r *registry) { r.RegisterActivity((*testActivityStruct)(nil)) },
		},
		{
			name: "RegisterActivity with anonymous struct pointer",
			fn:   func(r *registry) { r.RegisterActivity(&struct{}{}) },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRegistry()
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				tc.fn(r)
			}()
			require.NotNil(t, recovered)
			msg := recovered.(error).Error()
			require.Contains(t, msg, "temporalnostructactivities")
			require.Contains(t, msg, "RegisterActivityWithOptions")
		})
	}
}

func TestStructActivityDisabledAllowsMethodAndFunctionRegistration(t *testing.T) {
	var ts WorkflowTestSuite
	env := ts.NewTestActivityEnvironment()
	actStruct := &testActivityStruct{}
	env.RegisterActivityWithOptions(actStruct.SomeActivity, RegisterActivityOptions{Name: "SomeActivity"})
	env.RegisterActivityWithOptions(func(_ context.Context, name string) (string, error) {
		return "hello " + name, nil
	}, RegisterActivityOptions{Name: "Greet"})

	val, err := env.ExecuteActivity("SomeActivity")
	require.NoError(t, err)
	var out string
	require.NoError(t, val.Get(&out))
	require.Equal(t, "some activity on a struct", out)

	val, err = env.ExecuteActivity("Greet", "world")
	require.NoError(t, err)
	require.NoError(t, val.Get(&out))
	require.Equal(t, "hello world", out)

	r := newRegistry()
	require.NotPanics(t, func() {
		r.RegisterActivityWithOptions(actStruct.SomeActivity, RegisterActivityOptions{Name: "Bound"})
		r.RegisterActivity(testActivityReturnString)
	})
}
