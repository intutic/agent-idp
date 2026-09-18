/*
Copyright 2026 Agent-IDP Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package pgvector

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

func newBinding(namespace, name string) *platformv1alpha1.MemoryBinding {
	return &platformv1alpha1.MemoryBinding{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
}

func TestSchemaAndRoleName(t *testing.T) {
	mb := newBinding("tenant-a", "agent-notes")

	schema := schemaName(mb)
	if !strings.HasPrefix(schema, "mb_") {
		t.Errorf("schemaName = %q, want an mb_ prefix", schema)
	}
	role := roleName(mb)
	if role != schema+"_role" {
		t.Errorf("roleName = %q, want %q", role, schema+"_role")
	}
	if !identifierPattern.MatchString(schema) || !identifierPattern.MatchString(role) {
		t.Errorf("generated identifiers must match identifierPattern: schema=%q role=%q", schema, role)
	}

	// Deterministic: the same (namespace, name) must always hash to the same schema, so a
	// steady-state reconcile can find its own already-provisioned schema again.
	if again := schemaName(newBinding("tenant-a", "agent-notes")); again != schema {
		t.Errorf("schemaName is not deterministic: got %q then %q for the identical binding", schema, again)
	}
}

func TestSchemaName_DistinctNamespacesDontCollide(t *testing.T) {
	a := schemaName(newBinding("ns-a", "shared"))
	b := schemaName(newBinding("ns", "a-shared"))
	if a == b {
		t.Errorf("schemaName collided across distinct (namespace, name) pairs: %q", a)
	}
}

func TestBuildDSN(t *testing.T) {
	dsn := buildDSN("myrole", "p@ss/word", "pg.example.com:5432", "postgres")
	if !strings.HasPrefix(dsn, "postgres://myrole:") {
		t.Errorf("buildDSN = %q, want it to start with postgres://myrole:", dsn)
	}
	if strings.Contains(dsn, "p@ss/word") {
		t.Errorf("buildDSN = %q, password must be URL-escaped, not embedded raw", dsn)
	}
	if !strings.Contains(dsn, "@pg.example.com:5432/postgres") {
		t.Errorf("buildDSN = %q, want host/port/database preserved", dsn)
	}
	if !strings.Contains(dsn, "sslmode=disable") {
		t.Errorf("buildDSN = %q, want sslmode=disable for the in-cluster dev/e2e endpoint", dsn)
	}
}

func TestParseDimension(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{"", defaultDimension},
		{"768", 768},
		{"not-a-number", defaultDimension},
		{"-5", defaultDimension},
		{"0", defaultDimension},
	}
	for _, tc := range cases {
		if got := parseDimension(tc.raw); got != tc.want {
			t.Errorf("parseDimension(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestRoleSQL_HandlesBothCreateAndAlreadyExists(t *testing.T) {
	sql := roleSQL("mb_ns_a_role", "deadbeef")
	if !strings.Contains(sql, "CREATE ROLE mb_ns_a_role WITH LOGIN PASSWORD 'deadbeef'") {
		t.Errorf("roleSQL missing the CREATE branch: %s", sql)
	}
	if !strings.Contains(sql, "ALTER ROLE mb_ns_a_role WITH PASSWORD 'deadbeef'") {
		t.Errorf("roleSQL missing the ALTER (already-exists retry) branch: %s", sql)
	}
	if !strings.Contains(sql, "pg_roles WHERE rolname = 'mb_ns_a_role'") {
		t.Errorf("roleSQL should check pg_roles for the exact role name: %s", sql)
	}
}

func TestRandomPassword_IsHexAndUnpredictable(t *testing.T) {
	a, err := randomPassword()
	if err != nil {
		t.Fatalf("randomPassword: %v", err)
	}
	b, err := randomPassword()
	if err != nil {
		t.Fatalf("randomPassword: %v", err)
	}
	if a == b {
		t.Errorf("two randomPassword calls produced the same value: %q", a)
	}
	if len(a) != 32 {
		t.Errorf("randomPassword length = %d, want 32 (16 bytes hex-encoded)", len(a))
	}
	for _, c := range a {
		if !strings.ContainsRune("0123456789abcdef", c) {
			t.Fatalf("randomPassword contains a non-hex character %q — unsafe to interpolate directly into SQL: %q", c, a)
		}
	}
}

func TestIdentifier_PanicsOnUnexpectedCharacters(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("identifier() with a disallowed character should panic, not silently pass through")
		}
	}()
	identifier("mb_ns; DROP TABLE vectors;--")
}
