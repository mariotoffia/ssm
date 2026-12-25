// Package offlinetest tests the serializer against a local HTTP server that
// answers as AWS does, so the tests need no AWS account.
package offlinetest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/ioutil"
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

func denied() answer {
	return answer{http.StatusBadRequest,
		`{"__type":"AccessDeniedException","message":"not authorized to perform this action"}`}
}

// serve returns a serializer that sends its calls to a server with the answers,
// one for each action, the names of the actions called, and what is logged.
func serve(t *testing.T, answers map[string]answer) (*ssm.Serializer, *[]string, *bytes.Buffer) {
	t.Helper()

	called := &[]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = ioutil.ReadAll(r.Body)
		target := strings.Split(r.Header.Get("X-Amz-Target"), ".")
		action := target[len(target)-1]
		*called = append(*called, action)

		a, ok := answers[action]
		if !ok {
			a = answer{http.StatusBadRequest, `{"__type":"UnexpectedCall","message":"` + action + `"}`}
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

func ok(t *testing.T, v interface{}) answer {
	t.Helper()

	body, err := json.Marshal(v)
	require.NoError(t, err)

	return answer{http.StatusOK, string(body)}
}

func codeOf(err error) string {
	var refused smithy.APIError
	if errors.As(err, &refused) {
		return refused.ErrorCode()
	}

	return fmt.Sprintf("no error of AWS: %v", err)
}

func TestUnmarshalReturnsTheErrorOfAWS(t *testing.T) {
	value := map[string]interface{}{"Parameters": []map[string]string{{"Name": "/dev/" + secret + "/user", "Value": "bo"}}}

	for name, c := range map[string]struct {
		into    interface{}
		answers map[string]answer
	}{
		"parameter store": {&parameters{}, map[string]answer{"GetParameters": denied()}},
		"secrets manager": {&secrets{}, map[string]answer{"GetSecretValue": denied()}},
		"only the first of the two refuses": {&both{}, map[string]answer{
			"GetParameters": denied(), "GetSecretValue": ok(t, map[string]string{"Name": "key", "SecretString": "k"})}},
		"only the second of the two refuses": {&both{}, map[string]answer{
			"GetParameters": ok(t, value), "GetSecretValue": denied()}},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, logged := serve(t, c.answers)

			_, err := s.Unmarshal(c.into)

			require.Error(t, err)
			assert.Equal(t, "AccessDeniedException", codeOf(err))
			assert.NotContains(t, err.Error(), secret)
			assert.NotContains(t, logged.String(), secret)
		})
	}
}

func TestUnmarshalReadsTheSecretsWhenTheParameterStoreRefuses(t *testing.T) {
	s, _, _ := serve(t, map[string]answer{
		"GetParameters":  denied(),
		"GetSecretValue": ok(t, map[string]string{"Name": "key", "SecretString": "k"}),
	})

	var v both
	_, err := s.Unmarshal(&v)

	require.Error(t, err)
	assert.Equal(t, "k", v.Key)
}

func TestUnmarshalDoesNotCallTheParameterStoreWithoutParameters(t *testing.T) {
	s, called, _ := serve(t, map[string]answer{
		"GetSecretValue": ok(t, map[string]string{"Name": "key", "SecretString": "k"}),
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
		"GetParameters": ok(t, map[string]interface{}{
			"Parameters": []map[string]string{{"Name": "/dev/" + secret + "/user", "Value": "bo"}}}),
		"GetSecretValue": ok(t, map[string]string{"Name": "/dev/" + secret + "/key", "SecretString": "k"}),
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
		"GetParameters":  ok(t, map[string]interface{}{"InvalidParameters": []string{"/dev/" + secret + "/user"}}),
		"GetSecretValue": {http.StatusBadRequest, `{"__type":"ResourceNotFoundException","message":"not found"}`},
	})

	missing, err := s.Unmarshal(&both{})

	require.NoError(t, err)
	assert.Len(t, missing, 2)
	assert.Equal(t, "/dev/"+secret+"/user", missing["User"].RemoteName)
	assert.Contains(t, logged.String(), "User")
	assert.NotContains(t, logged.String(), secret)
}

func TestMarshalLogsNoValueItFailsToWrite(t *testing.T) {
	s, _, logged := serve(t, map[string]answer{"PutParameter": denied()})

	failed := s.Marshal(&parameters{User: "a-password"})

	require.Len(t, failed, 1)
	assert.Contains(t, logged.String(), "AccessDeniedException")
	assert.NotContains(t, logged.String(), "a-password")
}
