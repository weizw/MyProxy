package mapper

import (
	"context"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Connector/NET (MySql.Data 8.x) reads @@autocommit during connect
// (LoadServerProperties → serverProps) and Convert.ToInt32()s it inside
// LoadCharacterSetsAsync. An unmapped variable is answered as "" and the
// driver died with FormatException "Input string was not in a correct
// format" before any business SQL ran (TD.Merchants Login). These
// connect-time variables must be mapped to real numeric MySQL values,
// exactly as the real server answers them.

func TestGetMySQLVarValue_ConnectNumerics(t *testing.T) {
	testCases := []struct {
		name    string
		varName string
		want    string
	}{
		{"autocommit (MySql.Data Convert.ToInt32 at connect)", "autocommit", "1"},
		{"sql_auto_is_null (Connector/J handshake)", "sql_auto_is_null", "0"},
		{"auto_increment_offset (Connector/J handshake)", "auto_increment_offset", "1"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// StaticValue mappings resolve without touching the connection,
			// so a nil conn is safe here.
			v, found, err := GetMySQLVarValue(context.Background(), nil, tc.varName)
			require.NoError(t, err)
			require.True(t, found,
				"%s must be mapped: an unmapped @@variable answers \"\" and crashes MySql.Data at connect", tc.varName)
			assert.Equal(t, tc.want, v)
			_, parseErr := strconv.Atoi(v)
			assert.NoError(t, parseErr, "value must be numeric-parseable")
		})
	}
}
