package errors

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestErrors(t *testing.T) {
	t.Run("expand", func(t *testing.T) {
		err := Errorf("hello %s", "world")
		require.EqualError(t, err, "opcua: hello world")
	})
	t.Run("simple", func(t *testing.T) {
		err := New("hello")
		require.EqualError(t, err, "opcua: hello")
	})
	t.Run("parameter", func(t *testing.T) {
		err := New("hello %s")
		require.EqualError(t, err, "opcua: hello %s")
	})
}
