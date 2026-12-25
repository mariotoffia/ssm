// Package offlinetest tests the serializer against a local HTTP server that
// answers as AWS does, so the tests need no AWS account.
package offlinetest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mariotoffia/ssm"
)

// secret is in the path of every value the tests read, as when a person writes
// a password where the name of a record belongs.
const secret = "hunter2"

type parameters struct {
	User string `pms:"user"`
}

type secrets struct {
	Key string `asm:"key"`
}

type both struct {
	User string `pms:"user"`
	Key  string `asm:"key"`
}

// answer is what the server sends for one action, such as GetParameters.
type answer struct {
	status int
	body   string
}

var (
	denied = answer{http.StatusBadRequest,
		`{"__type":"AccessDeniedException","message":"not authorized to perform this action"}`}
	storedUser = answer{http.StatusOK,
		`{"Parameters":[{"Name":"/dev/` + secret + `/user","Value":"bo"}]}`}
	storedKey = answer{http.StatusOK,
		`{"Name":"/dev/` + secret + `/key","SecretString":"k"}`}
)

// serve returns a serializer that sends its calls to a server with the answers,
// one for each action, the names of the actions called, and what is logged. As
// AWS does, the server refuses to read more than 10 parameters in one call.
func serve(t *testing.T, answers map[string]answer) (*ssm.Serializer, *[]string, *bytes.Buffer) {
	t.Helper()

	called := &[]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := strings.Split(r.Header.Get("X-Amz-Target"), ".")
		action := target[len(target)-1]
		*called = append(*called, action)

		a, ok := answers[action]
		if !ok {
			a = answer{http.StatusBadRequest, `{"__type":"UnexpectedCall","message":"` + action + `"}`}
		}

		var request struct{ Names []string }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Names) > 10 {
			a = answer{http.StatusBadRequest, `{"__type":"ValidationException","message":"too many names"}`}
		}

		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		w.WriteHeader(a.status)
		_, _ = w.Write([]byte(a.body))
	}))

	logged := &bytes.Buffer{}
	before := log.Logger
	log.Logger = zerolog.New(logged).Level(zerolog.TraceLevel)

	t.Cleanup(func() {
		log.Logger = before
		server.Close()
	})

	config := aws.Config{
		Region: "eu-west-1",
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
		}),
		EndpointResolverWithOptions: aws.EndpointResolverWithOptionsFunc(
			func(string, string, ...interface{}) (aws.Endpoint, error) {
				return aws.Endpoint{URL: server.URL}, nil
			}),
	}

	return ssm.NewSsmSerializerFromConfig("dev", "svc", config).UsePrefix("/" + secret), called, logged
}

func TestUnmarshalReturnsTheErrorOfAWS(t *testing.T) {
	for name, c := range map[string]struct {
		into    interface{}
		answers map[string]answer
	}{
		"parameter store": {&parameters{}, map[string]answer{"GetParameters": denied}},
		"secrets manager": {&secrets{}, map[string]answer{"GetSecretValue": denied}},
		"only the first of the two refuses": {&both{}, map[string]answer{
			"GetParameters": denied, "GetSecretValue": storedKey}},
		"only the second of the two refuses": {&both{}, map[string]answer{
			"GetParameters": storedUser, "GetSecretValue": denied}},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, logged := serve(t, c.answers)

			_, err := s.Unmarshal(c.into)

			var refused smithy.APIError
			require.True(t, errors.As(err, &refused), "no error of AWS: %v", err)
			assert.Equal(t, "AccessDeniedException", refused.ErrorCode())
			assert.NotContains(t, err.Error(), secret)
			assert.NotContains(t, logged.String(), secret)
		})
	}
}

func TestUnmarshalReadsTheSecretsWhenTheParameterStoreRefuses(t *testing.T) {
	s, _, _ := serve(t, map[string]answer{
		"GetParameters":  denied,
		"GetSecretValue": storedKey,
	})

	var v both
	_, err := s.Unmarshal(&v)

	require.Error(t, err)
	assert.Equal(t, "k", v.Key)
}

func TestUnmarshalDoesNotCallTheParameterStoreWithoutParameters(t *testing.T) {
	s, called, _ := serve(t, map[string]answer{
		"GetSecretValue": storedKey,
	})

	var v secrets
	missing, err := s.Unmarshal(&v)

	require.NoError(t, err)
	assert.Empty(t, missing)
	assert.Equal(t, "k", v.Key)
	assert.Equal(t, []string{"GetSecretValue"}, *called)
}

func TestUnmarshalLogsNoPathOfWhatItReads(t *testing.T) {
	s, _, logged := serve(t, map[string]answer{
		"GetParameters":  storedUser,
		"GetSecretValue": storedKey,
	})

	var v both
	missing, err := s.Unmarshal(&v)

	require.NoError(t, err)
	assert.Empty(t, missing)
	assert.Equal(t, both{User: "bo", Key: "k"}, v)
	assert.Contains(t, logged.String(), "User")
	assert.NotContains(t, logged.String(), secret)
}

func TestUnmarshalTellsTheFieldsThatAreNotStored(t *testing.T) {
	s, _, logged := serve(t, map[string]answer{
		"GetParameters":  {http.StatusOK, `{"InvalidParameters":["/dev/` + secret + `/user"]}`},
		"GetSecretValue": {http.StatusBadRequest, `{"__type":"ResourceNotFoundException","message":"not found"}`},
	})

	missing, err := s.Unmarshal(&both{})

	require.NoError(t, err)
	assert.Len(t, missing, 2)
	assert.Equal(t, "/dev/"+secret+"/user", missing["User"].RemoteName)
	assert.Contains(t, logged.String(), "User")
	assert.NotContains(t, logged.String(), secret)
}

func TestUnmarshalReadsMoreThanTenParameters(t *testing.T) {
	var stored []string
	for i := 1; i <= 11; i++ {
		stored = append(stored, fmt.Sprintf(`{"Name":"/dev/%s/p%d","Value":"v%d"}`, secret, i, i))
	}

	s, called, _ := serve(t, map[string]answer{
		"GetParameters": {http.StatusOK, `{"Parameters":[` + strings.Join(stored, ",") + `]}`},
	})

	type eleven struct {
		P1  string `pms:"p1"`
		P2  string `pms:"p2"`
		P3  string `pms:"p3"`
		P4  string `pms:"p4"`
		P5  string `pms:"p5"`
		P6  string `pms:"p6"`
		P7  string `pms:"p7"`
		P8  string `pms:"p8"`
		P9  string `pms:"p9"`
		P10 string `pms:"p10"`
		P11 string `pms:"p11"`
	}

	var v eleven
	missing, err := s.Unmarshal(&v)

	require.NoError(t, err)
	assert.Empty(t, missing)
	assert.Equal(t, eleven{"v1", "v2", "v3", "v4", "v5", "v6", "v7", "v8", "v9", "v10", "v11"}, v)
	assert.Equal(t, []string{"GetParameters", "GetParameters"}, *called)
}

func TestMarshalLogsNoPathAndNoValue(t *testing.T) {
	// AWS quotes a value it does not accept.
	refused := answer{http.StatusBadRequest,
		`{"__type":"ValidationException","message":"Value 'a-password' at 'value' failed to satisfy constraint"}`}
	done := answer{http.StatusOK, `{}`}

	type tagged struct {
		User string `pms:"user, team=heat"`
		Key  string `asm:"key, team=heat"`
	}

	for name, c := range map[string]struct {
		from    interface{}
		answers map[string]answer
		failed  int
		logged  string
	}{
		"parameter written": {&parameters{User: "a-password"},
			map[string]answer{"PutParameter": done}, 0, "Successfully wrote User"},
		"parameter refused": {&parameters{User: "a-password"},
			map[string]answer{"PutParameter": refused}, 1, "Failed to write User"},
		"secret created": {&secrets{Key: "a-password"},
			map[string]answer{"CreateSecret": done}, 0, "Successfully wrote Key"},
		"secret updated": {&secrets{Key: "a-password"},
			map[string]answer{"CreateSecret": refused, "UpdateSecret": done}, 0, "Successfully wrote Key"},
		"secret refused": {&secrets{Key: "a-password"},
			map[string]answer{"CreateSecret": refused, "UpdateSecret": refused}, 1, "Failed to write Key"},
		"tags refused": {&tagged{User: "a-password", Key: "a-password"},
			map[string]answer{"PutParameter": done, "AddTagsToResource": refused,
				"CreateSecret": refused, "UpdateSecret": done, "TagResource": refused}, 2, "Failed to write tags on Key"},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, logged := serve(t, c.answers)

			failed := s.Marshal(c.from)

			assert.Len(t, failed, c.failed)
			for _, field := range failed {
				assert.Contains(t, field.Error.Error(), "ValidationException")
			}
			assert.Contains(t, logged.String(), c.logged)
			assert.NotContains(t, logged.String(), "a-password")
			assert.NotContains(t, logged.String(), secret)
		})
	}
}
