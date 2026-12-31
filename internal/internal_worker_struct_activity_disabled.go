//go:build temporalnostructactivities

package internal

import (
	"fmt"
	"reflect"
)

func (r *registry) registerActivityStructWithOptions(aStruct any, _ RegisterActivityOptions) error {
	return fmt.Errorf(
		"activity struct registration is disabled by the temporalnostructactivities build tag (type %s); "+
			"register methods individually with RegisterActivityWithOptions(s.Foo, activity.RegisterOptions{Name: \"Foo\"}) "+
			"or build without -tags temporalnostructactivities",
		reflect.TypeOf(aStruct).Elem(),
	)
}
