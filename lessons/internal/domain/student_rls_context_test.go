package domain

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStudentUnmarshalAcceptsUserSignedContextAndMarshalOmitsIt(t *testing.T) {
	const token = "opaque-user-signed-token"
	var student Student
	if err := json.Unmarshal([]byte(`{"id":42,"account_status":"active","rls_context_token":"`+token+`"}`), &student); err != nil {
		t.Fatalf("unmarshal Student: %v", err)
	}
	if student.ID != 42 || student.RLSContextToken != token {
		t.Fatalf("User context was not decoded: %+v", student)
	}
	encoded, err := json.Marshal(student)
	if err != nil {
		t.Fatalf("marshal Student: %v", err)
	}
	if strings.Contains(string(encoded), token) || strings.Contains(string(encoded), "rls_context_token") {
		t.Fatalf("database context token leaked into API JSON: %s", encoded)
	}
}
