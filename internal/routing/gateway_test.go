package routing

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/multicluster"
)

func TestGatewayRouter_Reconcile_CreatesHTTPRoutes(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"web", "api"},
			},
			Routing: v1alpha1.EnvironmentRouting{
				HeaderKey:   "x-custom-env",
				HeaderValue: "custom-val",
			},
		},
	}

	err := r.Reconcile(context.Background(), env)
	require.NoError(t, err)

	// Verify both HTTPRoutes were created
	for _, svc := range []string{"web", "api"} {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("gateway.networking.k8s.io/v1")
		u.SetKind("HTTPRoute")
		err = c.Get(context.Background(), client.ObjectKey{Name: "test-env-" + svc, Namespace: "default"}, u)
		require.NoError(t, err, "HTTPRoute for %s should exist", svc)

		// Verify header match
		rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
		require.Len(t, rules, 1)

		matches, _, _ := unstructured.NestedSlice(rules[0].(map[string]interface{}), "matches")
		headers, _, _ := unstructured.NestedSlice(matches[0].(map[string]interface{}), "headers")
		assert.Equal(t, "x-custom-env", headers[0].(map[string]interface{})["name"])
		assert.Equal(t, "custom-val", headers[0].(map[string]interface{})["value"])
		assert.Equal(t, "Exact", headers[0].(map[string]interface{})["type"])

		// Verify backendRefs
		backends, _, _ := unstructured.NestedSlice(rules[0].(map[string]interface{}), "backendRefs")
		require.Len(t, backends, 1)
		assert.Equal(t, "test-env-"+svc, backends[0].(map[string]interface{})["name"])
		assert.Equal(t, int64(8080), backends[0].(map[string]interface{})["port"])

		// Verify parentRefs
		parents, _, _ := unstructured.NestedSlice(u.Object, "spec", "parentRefs")
		require.Len(t, parents, 1)
		assert.Equal(t, "diverge-gateway", parents[0].(map[string]interface{})["name"])

		// Verify edge header stripping filter
		filters, _, _ := unstructured.NestedSlice(rules[0].(map[string]interface{}), "filters")
		require.Len(t, filters, 1)
		assert.Equal(t, "RequestHeaderModifier", filters[0].(map[string]interface{})["type"])
		headerModifier, _, _ := unstructured.NestedMap(filters[0].(map[string]interface{}), "requestHeaderModifier")
		removes, _, _ := unstructured.NestedSlice(headerModifier, "remove")
		assert.Contains(t, removes, "x-custom-env")
	}
}

func TestGatewayRouter_Reconcile_DefaultHeaders(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "feature-123",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"web"},
			},
			// No custom header config — should use defaults
		},
	}

	err := r.Reconcile(context.Background(), env)
	require.NoError(t, err)

	u := &unstructured.Unstructured{}
	u.SetAPIVersion("gateway.networking.k8s.io/v1")
	u.SetKind("HTTPRoute")
	err = c.Get(context.Background(), client.ObjectKey{Name: "feature-123-web", Namespace: "default"}, u)
	require.NoError(t, err)

	rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
	matches, _, _ := unstructured.NestedSlice(rules[0].(map[string]interface{}), "matches")
	headers, _, _ := unstructured.NestedSlice(matches[0].(map[string]interface{}), "headers")
	// Default header key and value
	assert.Equal(t, "x-diverge-env", headers[0].(map[string]interface{})["name"])
	assert.Equal(t, "feature-123", headers[0].(map[string]interface{})["value"])
}

func TestGatewayRouter_Reconcile_UpdatesExistingRoute(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	// Pre-create an HTTPRoute
	existing := &unstructured.Unstructured{}
	existing.SetAPIVersion("gateway.networking.k8s.io/v1")
	existing.SetKind("HTTPRoute")
	existing.SetName("test-env-web")
	existing.SetNamespace("default")
	existing.Object["spec"] = map[string]interface{}{
		"rules": []interface{}{},
	}
	require.NoError(t, c.Create(context.Background(), existing))

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"web"},
			},
			Routing: v1alpha1.EnvironmentRouting{
				HeaderKey: "x-updated",
			},
		},
	}

	err := r.Reconcile(context.Background(), env)
	require.NoError(t, err)

	// Verify updated spec
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("gateway.networking.k8s.io/v1")
	u.SetKind("HTTPRoute")
	err = c.Get(context.Background(), client.ObjectKey{Name: "test-env-web", Namespace: "default"}, u)
	require.NoError(t, err)

	rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
	require.Len(t, rules, 1, "should have updated rules")
	matches, _, _ := unstructured.NestedSlice(rules[0].(map[string]interface{}), "matches")
	headers, _, _ := unstructured.NestedSlice(matches[0].(map[string]interface{}), "headers")
	assert.Equal(t, "x-updated", headers[0].(map[string]interface{})["name"])
}

func TestGatewayRouter_Teardown_DeletesHTTPRoutes(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"web", "api"},
			},
		},
	}

	// Pre-create labeled HTTPRoutes (as Reconcile would)
	for _, svc := range []string{"web", "api"} {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("gateway.networking.k8s.io/v1")
		u.SetKind("HTTPRoute")
		u.SetName("test-env-" + svc)
		u.SetNamespace("default")
		u.SetLabels(map[string]string{
			"divergedev.com/environment": "test-env",
			"divergedev.com/managed-by":  "diverge",
		})
		require.NoError(t, c.Create(context.Background(), u))
	}

	err := r.Teardown(context.Background(), env)
	require.NoError(t, err)

	// Verify both deleted
	for _, svc := range []string{"web", "api"} {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("gateway.networking.k8s.io/v1")
		u.SetKind("HTTPRoute")
		err = c.Get(context.Background(), client.ObjectKey{Name: "test-env-" + svc, Namespace: "default"}, u)
		assert.Error(t, err, "HTTPRoute for %s should be deleted", svc)
	}
}

func TestGatewayRouter_Teardown_IgnoresNotFound(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"nonexistent"},
			},
		},
	}

	// Should not error when no labeled routes exist
	err := r.Teardown(context.Background(), env)
	require.NoError(t, err)
}

// CR1 regression: Teardown must clean up stale routes from removed services.
// Scenario: services go from [web, api] to [web] — the "api" route must be deleted.
func TestGatewayRouter_Teardown_CleansStaleRoutes(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	// Step 1: Reconcile with [web, api]
	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"web", "api"},
			},
		},
	}
	require.NoError(t, r.Reconcile(context.Background(), env))

	// Verify both routes exist
	for _, svc := range []string{"web", "api"} {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("gateway.networking.k8s.io/v1")
		u.SetKind("HTTPRoute")
		err := c.Get(context.Background(), client.ObjectKey{Name: "test-env-" + svc, Namespace: "default"}, u)
		require.NoError(t, err, "HTTPRoute for %s should exist after reconcile", svc)
	}

	// Step 2: Teardown with only [web] in ChangedServices.
	// Label-based teardown should still delete BOTH routes.
	env.Spec.Deploy.ChangedServices = []string{"web"}
	require.NoError(t, r.Teardown(context.Background(), env))

	// Verify BOTH routes are deleted (including stale "api")
	for _, svc := range []string{"web", "api"} {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("gateway.networking.k8s.io/v1")
		u.SetKind("HTTPRoute")
		err := c.Get(context.Background(), client.ObjectKey{Name: "test-env-" + svc, Namespace: "default"}, u)
		assert.Error(t, err, "HTTPRoute for %s should be deleted by label-based teardown", svc)
	}
}

func TestGatewayRouter_GetExternalURL(t *testing.T) {
	r := &GatewayRouter{}

	tests := []struct {
		name        string
		externalURL string
		envName     string
		want        string
	}{
		{
			name:        "substitutes env placeholder",
			externalURL: "https://{env}.preview.example.com",
			envName:     "feature-123",
			want:        "https://feature-123.preview.example.com",
		},
		{
			name:        "empty external URL",
			externalURL: "",
			envName:     "test",
			want:        "",
		},
		{
			name:        "no placeholder",
			externalURL: "https://preview.example.com",
			envName:     "test",
			want:        "https://preview.example.com",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := &v1alpha1.Environment{
				ObjectMeta: metav1.ObjectMeta{Name: tt.envName},
				Spec: v1alpha1.EnvironmentSpec{
					Routing: v1alpha1.EnvironmentRouting{
						ExternalURL: tt.externalURL,
					},
				},
			}
			assert.Equal(t, tt.want, r.GetExternalURL(env))
		})
	}
}

func TestGatewayRouter_Reconcile_UsesEnvNamespace(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	// No explicit Namespace — should fall back to env.Namespace
	r := &GatewayRouter{Client: c}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "my-ns",
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"web"},
			},
		},
	}

	err := r.Reconcile(context.Background(), env)
	require.NoError(t, err)

	u := &unstructured.Unstructured{}
	u.SetAPIVersion("gateway.networking.k8s.io/v1")
	u.SetKind("HTTPRoute")
	err = c.Get(context.Background(), client.ObjectKey{Name: "test-env-web", Namespace: "my-ns"}, u)
	require.NoError(t, err, "should use env.Namespace when GatewayRouter.Namespace is empty")
}

func TestGatewayRouter_Reconcile_ServiceConfigOverrides(t *testing.T) {
	tests := []struct {
		name          string
		serviceConfig *v1alpha1.ServicePreviewConfig
		wantParentRef string
		wantPort      int64
		wantHeaderKey string
	}{
		{
			name:          "defaults without ServiceConfig",
			serviceConfig: nil,
			wantParentRef: "diverge-gateway",
			wantPort:      8080,
			wantHeaderKey: "x-diverge-env",
		},
		{
			name: "custom parentRef",
			serviceConfig: &v1alpha1.ServicePreviewConfig{
				ParentRef: "banking-waypoint",
			},
			wantParentRef: "banking-waypoint",
			wantPort:      8080,
			wantHeaderKey: "x-diverge-env",
		},
		{
			name: "custom port",
			serviceConfig: &v1alpha1.ServicePreviewConfig{
				Port: 9090,
			},
			wantParentRef: "diverge-gateway",
			wantPort:      9090,
			wantHeaderKey: "x-diverge-env",
		},
		{
			name: "custom headerKey",
			serviceConfig: &v1alpha1.ServicePreviewConfig{
				HeaderKey: "x-preview-id",
			},
			wantParentRef: "diverge-gateway",
			wantPort:      8080,
			wantHeaderKey: "x-preview-id",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fake.NewClientBuilder().Build()
			r := &GatewayRouter{Client: c, Namespace: "default"}

			env := &v1alpha1.Environment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-env",
					Namespace: "default",
				},
				Spec: v1alpha1.EnvironmentSpec{
					Deploy: v1alpha1.EnvironmentDeploy{
						ChangedServices: []string{"web"},
					},
					Routing: v1alpha1.EnvironmentRouting{
						HeaderKey:   "x-diverge-env",
						HeaderValue: "test-env",
					},
					ServiceConfig: tt.serviceConfig,
				},
			}

			err := r.Reconcile(context.Background(), env)
			require.NoError(t, err)

			u := &unstructured.Unstructured{}
			u.SetAPIVersion("gateway.networking.k8s.io/v1")
			u.SetKind("HTTPRoute")
			err = c.Get(context.Background(), client.ObjectKey{Name: "test-env-web", Namespace: "default"}, u)
			require.NoError(t, err)

			parents, _, _ := unstructured.NestedSlice(u.Object, "spec", "parentRefs")
			require.Len(t, parents, 1)
			assert.Equal(t, tt.wantParentRef, parents[0].(map[string]interface{})["name"])

			rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
			backends, _, _ := unstructured.NestedSlice(rules[0].(map[string]interface{}), "backendRefs")
			require.Len(t, backends, 1)
			assert.Equal(t, tt.wantPort, backends[0].(map[string]interface{})["port"])

			matches, _, _ := unstructured.NestedSlice(rules[0].(map[string]interface{}), "matches")
			headers, _, _ := unstructured.NestedSlice(matches[0].(map[string]interface{}), "headers")
			assert.Equal(t, tt.wantHeaderKey, headers[0].(map[string]interface{})["name"])
		})
	}
}

func TestGatewayRouter_Reconcile_Errors(t *testing.T) {
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, client client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			return errors.New("get error")
		},
	}).Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "test-env", Namespace: "default"},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"web"},
			},
		},
	}

	err := r.Reconcile(context.Background(), env)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "get error")
}

func TestGatewayRouter_Teardown_Errors(t *testing.T) {
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, client client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			return errors.New("list error")
		},
	}).Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "test-env", Namespace: "default"},
	}

	err := r.Teardown(context.Background(), env)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "list error")
}

func TestGatewayRouter_Reconcile_PathPrefix(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"web"},
			},
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				PathPrefix: "/api/test",
			},
		},
	}

	err := r.Reconcile(context.Background(), env)
	require.NoError(t, err)

	u := &unstructured.Unstructured{}
	u.SetAPIVersion("gateway.networking.k8s.io/v1")
	u.SetKind("HTTPRoute")
	err = c.Get(context.Background(), client.ObjectKey{Name: "test-env-web", Namespace: "default"}, u)
	require.NoError(t, err)

	rules, found, err := unstructured.NestedSlice(u.Object, "spec", "rules")
	require.NoError(t, err)
	require.True(t, found, "spec.rules should exist")
	require.NotEmpty(t, rules)

	rule, ok := rules[0].(map[string]interface{})
	require.True(t, ok, "rule should be a map")
	matches, found, err := unstructured.NestedSlice(rule, "matches")
	require.NoError(t, err)
	require.True(t, found, "matches should exist")
	require.NotEmpty(t, matches)

	match, ok := matches[0].(map[string]interface{})
	require.True(t, ok, "match should be a map")

	// Verify path match
	pathMatch, found, err := unstructured.NestedMap(match, "path")
	require.NoError(t, err)
	require.True(t, found, "path match should exist")
	assert.Equal(t, "/api/test", pathMatch["value"])
	assert.Equal(t, "PathPrefix", pathMatch["type"])
}

func TestGatewayRouter_Reconcile_MeshRoutes(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"web"},
			},
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				ServiceName: "web-svc",
			},
		},
	}

	err := r.Reconcile(context.Background(), env)
	require.NoError(t, err)

	// Verify mesh HTTPRoute was created and has no filters
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("gateway.networking.k8s.io/v1")
	u.SetKind("HTTPRoute")
	err = c.Get(context.Background(), client.ObjectKey{Name: "test-env-web-mesh", Namespace: "default"}, u)
	require.NoError(t, err)

	rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
	require.Len(t, rules, 2)

	_, found, _ := unstructured.NestedSlice(rules[0].(map[string]interface{}), "filters")
	assert.False(t, found, "mesh route should not have filters")
	fallbackRefs, _, _ := unstructured.NestedSlice(rules[1].(map[string]interface{}), "backendRefs")
	require.Len(t, fallbackRefs, 1)
	assert.Equal(t, "web-svc", fallbackRefs[0].(map[string]interface{})["name"])
}

func TestGatewayRouter_Reconcile_StickyCookie(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	tests := []struct {
		name        string
		envName     string
		headerKey   string
		headerValue string
		protocol    string
		mode        string
		cookieSpec  *v1alpha1.CookieSpec
		wantCookie  bool
		wantRegex   string
		wantSetC    string
	}{
		{
			name:        "Cookie enabled with defaults",
			envName:     "feat-1",
			headerKey:   "x-env",
			headerValue: "feat-1",
			cookieSpec:  &v1alpha1.CookieSpec{Enabled: true},
			wantCookie:  true,
			wantRegex:   `(?:^|;\s*)x-env=feat-1(?:;|$)`,
			wantSetC:    `x-env=feat-1; Path=/; Max-Age=86400; SameSite=Lax`,
		},
		{
			name:        "Regex injection escaped",
			envName:     "feat.1",
			headerKey:   "x-env",
			headerValue: "feat.1",
			cookieSpec:  &v1alpha1.CookieSpec{Enabled: true},
			wantCookie:  true,
			wantRegex:   `(?:^|;\s*)x-env=feat\.1(?:;|$)`,
			wantSetC:    `x-env=feat.1; Path=/; Max-Age=86400; SameSite=Lax`,
		},
		{
			name:        "SameSite None includes Secure",
			envName:     "feat-1",
			headerKey:   "x-env",
			headerValue: "feat-1",
			cookieSpec:  &v1alpha1.CookieSpec{Enabled: true, SameSite: "None"},
			wantCookie:  true,
			wantRegex:   `(?:^|;\s*)x-env=feat-1(?:;|$)`,
			wantSetC:    `x-env=feat-1; Path=/; Max-Age=86400; SameSite=None; Secure`,
		},
		{
			name:        "Explicit Secure flag with Lax",
			envName:     "feat-1",
			headerKey:   "x-env",
			headerValue: "feat-1",
			cookieSpec:  &v1alpha1.CookieSpec{Enabled: true, SameSite: "Lax", Secure: true},
			wantCookie:  true,
			wantRegex:   `(?:^|;\s*)x-env=feat-1(?:;|$)`,
			wantSetC:    `x-env=feat-1; Path=/; Max-Age=86400; SameSite=Lax; Secure`,
		},
		{
			name:        "Custom MaxAge",
			envName:     "feat-1",
			headerKey:   "x-env",
			headerValue: "feat-1",
			cookieSpec:  &v1alpha1.CookieSpec{Enabled: true, MaxAge: 3600},
			wantCookie:  true,
			wantRegex:   `(?:^|;\s*)x-env=feat-1(?:;|$)`,
			wantSetC:    `x-env=feat-1; Path=/; Max-Age=3600; SameSite=Lax`,
		},
		{
			name:        "Subdomain mode prevents cookie match and Set-Cookie",
			envName:     "feat-1",
			headerKey:   "x-env",
			headerValue: "feat-1",
			mode:        "subdomain",
			cookieSpec:  &v1alpha1.CookieSpec{Enabled: true},
			wantCookie:  false,
		},
		{
			name:        "GRPCRoute prevents Set-Cookie",
			envName:     "feat-1",
			headerKey:   "x-env",
			headerValue: "feat-1",
			protocol:    "grpc",
			cookieSpec:  &v1alpha1.CookieSpec{Enabled: true},
			wantCookie:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := &v1alpha1.Environment{
				ObjectMeta: metav1.ObjectMeta{Name: tt.envName, Namespace: "default"},
				Spec: v1alpha1.EnvironmentSpec{
					Deploy: v1alpha1.EnvironmentDeploy{
						ChangedServices: []string{"web"},
					},
					Routing: v1alpha1.EnvironmentRouting{
						HeaderKey:   tt.headerKey,
						HeaderValue: tt.headerValue,
						Cookie:      tt.cookieSpec,
						Mode:        tt.mode,
						BaseDomain:  "example.com",
					},
					ServiceConfig: &v1alpha1.ServicePreviewConfig{
						Protocol: tt.protocol,
					},
				},
			}

			err := r.Reconcile(context.Background(), env)
			require.NoError(t, err)

			kind := "HTTPRoute"
			apiVersion := "gateway.networking.k8s.io/v1"
			if tt.protocol == "grpc" {
				kind = "GRPCRoute"
				apiVersion = "gateway.networking.k8s.io/v1"
			}

			u := &unstructured.Unstructured{}
			u.SetAPIVersion(apiVersion)
			u.SetKind(kind)
			err = c.Get(context.Background(), client.ObjectKey{Name: tt.envName + "-web", Namespace: "default"}, u)
			require.NoError(t, err)

			rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
			require.Len(t, rules, 1)

			matches, _, _ := unstructured.NestedSlice(rules[0].(map[string]interface{}), "matches")
			if tt.wantCookie {
				require.Len(t, matches, 2, "expected header match and cookie match")

				// header precedence: header match first
				headers0, _, _ := unstructured.NestedSlice(matches[0].(map[string]interface{}), "headers")
				assert.Equal(t, "Exact", headers0[0].(map[string]interface{})["type"])
				assert.Equal(t, tt.headerKey, headers0[0].(map[string]interface{})["name"])

				// cookie match second
				headers1, _, _ := unstructured.NestedSlice(matches[1].(map[string]interface{}), "headers")
				assert.Equal(t, "RegularExpression", headers1[0].(map[string]interface{})["type"])
				assert.Equal(t, "Cookie", headers1[0].(map[string]interface{})["name"])
				assert.Equal(t, tt.wantRegex, headers1[0].(map[string]interface{})["value"])
			} else {
				require.Len(t, matches, 1, "expected only 1 match (either header or hostname)")
			}

			filters, _, _ := unstructured.NestedSlice(rules[0].(map[string]interface{}), "filters")
			hasSetCookie := false
			for _, f := range filters {
				fMap := f.(map[string]interface{})
				if fMap["type"] == "ResponseHeaderModifier" {
					rm, _, _ := unstructured.NestedMap(fMap, "responseHeaderModifier")
					add, _, _ := unstructured.NestedSlice(rm, "add")
					for _, h := range add {
						hMap := h.(map[string]interface{})
						if hMap["name"] == "Set-Cookie" {
							hasSetCookie = true
							assert.Equal(t, tt.wantSetC, hMap["value"])
						}
					}
				}
			}

			if tt.wantCookie {
				assert.True(t, hasSetCookie, "expected Set-Cookie filter")
			} else {
				assert.False(t, hasSetCookie, "did not expect Set-Cookie filter")
			}
		})
	}
}

func TestGatewayRouter_Reconcile_CookieRegexDoesNotMatchOverlapping(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "feat-1", Namespace: "default"},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"web"},
			},
			Routing: v1alpha1.EnvironmentRouting{
				HeaderKey:   "x-env",
				HeaderValue: "feat-1",
				Cookie:      &v1alpha1.CookieSpec{Enabled: true},
			},
		},
	}

	err := r.Reconcile(context.Background(), env)
	require.NoError(t, err)

	u := &unstructured.Unstructured{}
	u.SetAPIVersion("gateway.networking.k8s.io/v1")
	u.SetKind("HTTPRoute")
	err = c.Get(context.Background(), client.ObjectKey{Name: "feat-1-web", Namespace: "default"}, u)
	require.NoError(t, err)

	rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
	matches, _, _ := unstructured.NestedSlice(rules[0].(map[string]interface{}), "matches")
	headers, _, _ := unstructured.NestedSlice(matches[1].(map[string]interface{}), "headers")
	pattern := headers[0].(map[string]interface{})["value"].(string)

	importRegexp := regexp.MustCompile(pattern)

	assert.True(t, importRegexp.MatchString("x-env=feat-1"))
	assert.True(t, importRegexp.MatchString("x-env=feat-1; Other=cookie"))
	assert.True(t, importRegexp.MatchString("Other=cookie; x-env=feat-1"))
	assert.False(t, importRegexp.MatchString("x-env=feat-10"), "feat-1 should not match feat-10")
	assert.False(t, importRegexp.MatchString("my-x-env=feat-1"), "should match whole key")
}

func TestGatewayRouter_Reconcile_WebSocket(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"web"},
			},
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				WebSocket: &v1alpha1.WebSocketSpec{
					Enabled: true,
				},
			},
		},
	}

	err := r.Reconcile(context.Background(), env)
	require.NoError(t, err)

	u := &unstructured.Unstructured{}
	u.SetAPIVersion("gateway.networking.k8s.io/v1")
	u.SetKind("HTTPRoute")
	err = c.Get(context.Background(), client.ObjectKey{Name: "test-env-web", Namespace: "default"}, u)
	require.NoError(t, err)

	rules, found, err := unstructured.NestedSlice(u.Object, "spec", "rules")
	require.NoError(t, err)
	require.True(t, found, "spec.rules should exist")
	require.Len(t, rules, 1)

	rule := rules[0].(map[string]interface{})
	timeouts, found, err := unstructured.NestedMap(rule, "timeouts")
	require.NoError(t, err)
	require.True(t, found, "timeouts should exist")
	assert.Equal(t, "0s", timeouts["request"])
}

func TestGatewayRouter_Reconcile_WebSocketWithPath(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"web"},
			},
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				WebSocket: &v1alpha1.WebSocketSpec{
					Enabled: true,
					Path:    "/ws",
					Timeout: "3600s",
				},
			},
		},
	}

	err := r.Reconcile(context.Background(), env)
	require.NoError(t, err)

	u := &unstructured.Unstructured{}
	u.SetAPIVersion("gateway.networking.k8s.io/v1")
	u.SetKind("HTTPRoute")
	err = c.Get(context.Background(), client.ObjectKey{Name: "test-env-web", Namespace: "default"}, u)
	require.NoError(t, err)

	rules, found, err := unstructured.NestedSlice(u.Object, "spec", "rules")
	require.NoError(t, err)
	require.True(t, found, "spec.rules should exist")
	require.Len(t, rules, 2) // One for /ws, one for everything else

	// Check WS rule
	wsRule := rules[0].(map[string]interface{})
	timeouts, found, err := unstructured.NestedMap(wsRule, "timeouts")
	require.NoError(t, err)
	require.True(t, found, "timeouts should exist on WS rule")
	assert.Equal(t, "3600s", timeouts["request"])

	wsMatches, _, _ := unstructured.NestedSlice(wsRule, "matches")
	wsMatch := wsMatches[0].(map[string]interface{})
	pathMatch, _, _ := unstructured.NestedMap(wsMatch, "path")
	assert.Equal(t, "/ws", pathMatch["value"])

	// Check default rule
	defaultRule := rules[1].(map[string]interface{})
	_, defaultHasTimeouts, _ := unstructured.NestedMap(defaultRule, "timeouts")
	assert.False(t, defaultHasTimeouts, "default rule should not have timeouts")
}

func TestGatewayRouter_Reconcile_WebSocketPathPrefixComposition(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"web"},
			},
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				PathPrefix: "/api/v1",
				WebSocket: &v1alpha1.WebSocketSpec{
					Enabled: true,
					Path:    "/ws",
				},
			},
		},
	}

	err := r.Reconcile(context.Background(), env)
	require.NoError(t, err)

	u := &unstructured.Unstructured{}
	u.SetAPIVersion("gateway.networking.k8s.io/v1")
	u.SetKind("HTTPRoute")
	err = c.Get(context.Background(), client.ObjectKey{Name: "test-env-web", Namespace: "default"}, u)
	require.NoError(t, err)

	rules, found, err := unstructured.NestedSlice(u.Object, "spec", "rules")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, rules, 2)

	wsRule := rules[0].(map[string]interface{})
	wsMatches, _, _ := unstructured.NestedSlice(wsRule, "matches")
	wsMatch := wsMatches[0].(map[string]interface{})
	pathMatch, _, _ := unstructured.NestedMap(wsMatch, "path")
	assert.Equal(t, "/api/v1/ws", pathMatch["value"])
}

func TestGatewayRouter_Reconcile_WebSocketScoping(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"web", "api"},
			},
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				ServiceName: "api",
				WebSocket: &v1alpha1.WebSocketSpec{
					Enabled: true,
					Path:    "/ws",
				},
			},
		},
	}

	err := r.Reconcile(context.Background(), env)
	require.NoError(t, err)

	// API service should have WS rule (2 rules)
	uAPI := &unstructured.Unstructured{}
	uAPI.SetAPIVersion("gateway.networking.k8s.io/v1")
	uAPI.SetKind("HTTPRoute")
	err = c.Get(context.Background(), client.ObjectKey{Name: "test-env-api", Namespace: "default"}, uAPI)
	require.NoError(t, err)
	rulesAPI, _, _ := unstructured.NestedSlice(uAPI.Object, "spec", "rules")
	assert.Len(t, rulesAPI, 2)

	// Web service should NOT have WS rule (1 rule)
	uWeb := &unstructured.Unstructured{}
	uWeb.SetAPIVersion("gateway.networking.k8s.io/v1")
	uWeb.SetKind("HTTPRoute")
	err = c.Get(context.Background(), client.ObjectKey{Name: "test-env-web", Namespace: "default"}, uWeb)
	require.NoError(t, err)
	rulesWeb, _, _ := unstructured.NestedSlice(uWeb.Object, "spec", "rules")
	assert.Len(t, rulesWeb, 1)
}

func TestGatewayRouter_Reconcile_CrossNamespaceReferenceGrant(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				Namespace:       "create",
				ChangedServices: []string{"web"},
			},
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				WebSocket: &v1alpha1.WebSocketSpec{
					Enabled: true,
					Path:    "/ws",
				},
			},
		},
	}

	previewNS := env.PreviewNamespace()
	require.NotEqual(t, "default", previewNS)

	err := r.Reconcile(context.Background(), env)
	require.NoError(t, err)

	// Verify HTTPRoute has backendRefs[0].namespace = previewNS on both rules (wsRule and main rule)
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("gateway.networking.k8s.io/v1")
	u.SetKind("HTTPRoute")
	err = c.Get(context.Background(), client.ObjectKey{Name: "test-env-web", Namespace: "default"}, u)
	require.NoError(t, err)

	rules, found, err := unstructured.NestedSlice(u.Object, "spec", "rules")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, rules, 2)

	for i, rawRule := range rules {
		rule := rawRule.(map[string]interface{})
		backends, _, _ := unstructured.NestedSlice(rule, "backendRefs")
		require.Len(t, backends, 1, "rule %d should have 1 backendRef", i)
		backend := backends[0].(map[string]interface{})
		assert.Equal(t, "test-env-web", backend["name"])
		assert.Equal(t, previewNS, backend["namespace"], "rule %d backendRef should target preview namespace", i)
	}

	// Verify ReferenceGrant was created in previewNS
	grant := &unstructured.Unstructured{}
	grant.SetAPIVersion("gateway.networking.k8s.io/v1beta1")
	grant.SetKind("ReferenceGrant")
	err = c.Get(context.Background(), client.ObjectKey{Name: "diverge-test-env-grant", Namespace: previewNS}, grant)
	require.NoError(t, err)

	assert.Equal(t, "test-env", grant.GetLabels()["divergedev.com/environment"])
	assert.Equal(t, "diverge", grant.GetLabels()["divergedev.com/managed-by"])

	fromSlice, found, err := unstructured.NestedSlice(grant.Object, "spec", "from")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, fromSlice, 2)
	assert.Equal(t, map[string]interface{}{
		"group":     "gateway.networking.k8s.io",
		"kind":      "HTTPRoute",
		"namespace": "default",
	}, fromSlice[0])
	assert.Equal(t, map[string]interface{}{
		"group":     "gateway.networking.k8s.io",
		"kind":      "GRPCRoute",
		"namespace": "default",
	}, fromSlice[1])

	toSlice, found, err := unstructured.NestedSlice(grant.Object, "spec", "to")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, toSlice, 1)
	assert.Equal(t, map[string]interface{}{
		"group": "",
		"kind":  "Service",
		"name":  "test-env-web",
	}, toSlice[0])

	// Verify Teardown deletes the ReferenceGrant in previewNS
	err = r.Teardown(context.Background(), env)
	require.NoError(t, err)

	err = c.Get(context.Background(), client.ObjectKey{Name: "diverge-test-env-grant", Namespace: previewNS}, grant)
	assert.Error(t, err, "ReferenceGrant in preview namespace should be deleted on Teardown")
}

func TestGatewayRouter_Reconcile_GatewayNamespaceAnnotation(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
			Annotations: map[string]string{
				"divergedev.com/gateway-namespace": "istio-ingress",
			},
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"web"},
			},
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				ServiceName: "web-svc",
			},
		},
	}

	err := r.Reconcile(context.Background(), env)
	require.NoError(t, err)

	// North-south HTTPRoute should set parentRefs[0].namespace = "istio-ingress"
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("gateway.networking.k8s.io/v1")
	u.SetKind("HTTPRoute")
	err = c.Get(context.Background(), client.ObjectKey{Name: "test-env-web", Namespace: "default"}, u)
	require.NoError(t, err)

	parents, _, _ := unstructured.NestedSlice(u.Object, "spec", "parentRefs")
	require.Len(t, parents, 1)
	parent := parents[0].(map[string]interface{})
	assert.Equal(t, "diverge-gateway", parent["name"])
	assert.Equal(t, "istio-ingress", parent["namespace"])

	// GAMMA mesh route (Service parentRef) should NOT set parentRefs[0].namespace
	meshRoute := &unstructured.Unstructured{}
	meshRoute.SetAPIVersion("gateway.networking.k8s.io/v1")
	meshRoute.SetKind("HTTPRoute")
	err = c.Get(context.Background(), client.ObjectKey{Name: "test-env-web-mesh", Namespace: "default"}, meshRoute)
	require.NoError(t, err)

	meshParents, _, _ := unstructured.NestedSlice(meshRoute.Object, "spec", "parentRefs")
	require.Len(t, meshParents, 1)
	meshParent := meshParents[0].(map[string]interface{})
	assert.Equal(t, "web-svc", meshParent["name"])
	assert.Equal(t, "Service", meshParent["kind"])
	assert.Nil(t, meshParent["namespace"], "GAMMA Service parentRef should not have gateway-namespace")
}

func TestGatewayRouter_Reconcile_MeshServiceNamedGateway(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-env",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"payment-gateway"},
			},
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				ServiceName: "payment-gateway",
			},
		},
	}

	err := r.Reconcile(context.Background(), env)
	require.NoError(t, err)

	meshRoute := &unstructured.Unstructured{}
	meshRoute.SetAPIVersion("gateway.networking.k8s.io/v1")
	meshRoute.SetKind("HTTPRoute")
	err = c.Get(context.Background(), client.ObjectKey{Name: "test-env-payment-gateway-mesh", Namespace: "default"}, meshRoute)
	require.NoError(t, err)

	parents, _, _ := unstructured.NestedSlice(meshRoute.Object, "spec", "parentRefs")
	require.Len(t, parents, 1)
	parent := parents[0].(map[string]interface{})
	assert.Equal(t, "payment-gateway", parent["name"])
	assert.Equal(t, "Service", parent["kind"])
	assert.Equal(t, "", parent["group"])

	// Mesh route must NOT strip the routing header and must preserve baseline catch-all fallback
	rules, _, _ := unstructured.NestedSlice(meshRoute.Object, "spec", "rules")
	require.Len(t, rules, 2)
	_, hasFilters, _ := unstructured.NestedSlice(rules[0].(map[string]interface{}), "filters")
	assert.False(t, hasFilters, "GAMMA mesh route for payment-gateway must not have edge header-stripping filters")
	fallbackRefs, _, _ := unstructured.NestedSlice(rules[1].(map[string]interface{}), "backendRefs")
	require.Len(t, fallbackRefs, 1)
	assert.Equal(t, "payment-gateway", fallbackRefs[0].(map[string]interface{})["name"])
}

func TestGatewayRouter_Reconcile_ParentRefDisambiguation_ProdIngressGateway(t *testing.T) {
	t.Run("cluster lookup finds Gateway named prod-ingress", func(t *testing.T) {
		gw := &unstructured.Unstructured{}
		gw.SetAPIVersion("gateway.networking.k8s.io/v1")
		gw.SetKind("Gateway")
		gw.SetName("prod-ingress")
		gw.SetNamespace("default")

		c := fake.NewClientBuilder().WithObjects(gw).Build()
		r := &GatewayRouter{Client: c, Namespace: "default"}

		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "test-env", Namespace: "default"},
			Spec: v1alpha1.EnvironmentSpec{
				Deploy: v1alpha1.EnvironmentDeploy{ChangedServices: []string{"web"}},
				ServiceConfig: &v1alpha1.ServicePreviewConfig{
					ParentRef: "prod-ingress",
				},
			},
		}

		require.NoError(t, r.Reconcile(context.Background(), env))

		u := &unstructured.Unstructured{}
		u.SetAPIVersion("gateway.networking.k8s.io/v1")
		u.SetKind("HTTPRoute")
		require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "test-env-web", Namespace: "default"}, u))

		parents, _, _ := unstructured.NestedSlice(u.Object, "spec", "parentRefs")
		require.Len(t, parents, 1)
		parent := parents[0].(map[string]interface{})
		assert.Equal(t, "prod-ingress", parent["name"])
		assert.Nil(t, parent["kind"], "Gateway parentRef should not have kind=Service")
	})

	t.Run("annotation divergedev.com/parent-kind=Gateway", func(t *testing.T) {
		c := fake.NewClientBuilder().Build()
		r := &GatewayRouter{Client: c, Namespace: "default"}

		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-env",
				Namespace: "default",
				Annotations: map[string]string{
					AnnotationParentKind: "Gateway",
				},
			},
			Spec: v1alpha1.EnvironmentSpec{
				Deploy: v1alpha1.EnvironmentDeploy{ChangedServices: []string{"web"}},
				ServiceConfig: &v1alpha1.ServicePreviewConfig{
					ParentRef: "prod-ingress",
				},
			},
		}

		require.NoError(t, r.Reconcile(context.Background(), env))

		u := &unstructured.Unstructured{}
		u.SetAPIVersion("gateway.networking.k8s.io/v1")
		u.SetKind("HTTPRoute")
		require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "test-env-web", Namespace: "default"}, u))

		parents, _, _ := unstructured.NestedSlice(u.Object, "spec", "parentRefs")
		require.Len(t, parents, 1)
		parent := parents[0].(map[string]interface{})
		assert.Equal(t, "prod-ingress", parent["name"])
		assert.Nil(t, parent["kind"], "Gateway parentRef should not have kind=Service")
	})

	t.Run("explicit prefix Gateway/prod-ingress", func(t *testing.T) {
		c := fake.NewClientBuilder().Build()
		r := &GatewayRouter{Client: c, Namespace: "default"}

		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "test-env", Namespace: "default"},
			Spec: v1alpha1.EnvironmentSpec{
				Deploy: v1alpha1.EnvironmentDeploy{ChangedServices: []string{"web"}},
				ServiceConfig: &v1alpha1.ServicePreviewConfig{
					ParentRef: "Gateway/prod-ingress",
				},
			},
		}

		require.NoError(t, r.Reconcile(context.Background(), env))

		u := &unstructured.Unstructured{}
		u.SetAPIVersion("gateway.networking.k8s.io/v1")
		u.SetKind("HTTPRoute")
		require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "test-env-web", Namespace: "default"}, u))

		parents, _, _ := unstructured.NestedSlice(u.Object, "spec", "parentRefs")
		require.Len(t, parents, 1)
		parent := parents[0].(map[string]interface{})
		assert.Equal(t, "prod-ingress", parent["name"])
		assert.Nil(t, parent["kind"], "Gateway parentRef should not have kind=Service")
	})

	t.Run("propagates non-NotFound error during Gateway lookup", func(t *testing.T) {
		c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if obj.GetObjectKind().GroupVersionKind().Kind == "Gateway" {
					return errors.New("apiserver unavailable")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()
		r := &GatewayRouter{Client: c, Namespace: "default"}

		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{Name: "test-env", Namespace: "default"},
			Spec: v1alpha1.EnvironmentSpec{
				Deploy: v1alpha1.EnvironmentDeploy{ChangedServices: []string{"web"}},
				ServiceConfig: &v1alpha1.ServicePreviewConfig{
					ParentRef: "prod-ingress",
				},
			},
		}

		err := r.Reconcile(context.Background(), env)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to look up Gateway default/prod-ingress")
		assert.Contains(t, err.Error(), "apiserver unavailable")
	})
}

func TestGatewayRouter_Reconcile_ExternalDNSAndCertManagerAnnotations(t *testing.T) {
	gw := &unstructured.Unstructured{}
	gw.SetAPIVersion("gateway.networking.k8s.io/v1")
	gw.SetKind("Gateway")
	gw.SetName("diverge-gateway")
	gw.SetNamespace("default")

	c := fake.NewClientBuilder().WithObjects(gw).Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pr-42",
			Namespace: "default",
			Annotations: map[string]string{
				AnnotationExternalDNS:                  "true",
				AnnotationClusterIssuer:                "letsencrypt-prod",
				"external-dns.alpha.kubernetes.io/ttl": "60",
			},
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"web"},
			},
			Routing: v1alpha1.EnvironmentRouting{
				Mode:       "subdomain",
				BaseDomain: "preview.example.com",
			},
		},
	}

	require.NoError(t, r.Reconcile(context.Background(), env))

	u := &unstructured.Unstructured{}
	u.SetAPIVersion("gateway.networking.k8s.io/v1")
	u.SetKind("HTTPRoute")
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "pr-42-web", Namespace: "default"}, u))

	ann := u.GetAnnotations()
	require.NotNil(t, ann)
	assert.Equal(t, "pr-42.preview.example.com", ann["external-dns.alpha.kubernetes.io/hostname"])
	assert.Equal(t, "60", ann["external-dns.alpha.kubernetes.io/ttl"])
	assert.NotContains(t, ann, "cert-manager.io/cluster-issuer", "cert-manager annotations must not be placed on HTTPRoute")
	assert.NotContains(t, ann, "cert-manager.io/issuer", "cert-manager annotations must not be placed on HTTPRoute")

	// Shared Gateway (without divergedev.com/environment=pr-42 ownership) must NOT be mutated
	updatedGW := &unstructured.Unstructured{}
	updatedGW.SetAPIVersion("gateway.networking.k8s.io/v1")
	updatedGW.SetKind("Gateway")
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "diverge-gateway", Namespace: "default"}, updatedGW))
	assert.Empty(t, updatedGW.GetAnnotations()["cert-manager.io/cluster-issuer"], "shared Gateway annotations must not be mutated")

	// When the Gateway has an explicit per-environment ownership contract, its issuer annotation is updated
	updatedGW.SetLabels(map[string]string{
		"divergedev.com/environment": "pr-42",
		"divergedev.com/managed-by":  "diverge",
	})
	require.NoError(t, c.Update(context.Background(), updatedGW))
	require.NoError(t, r.Reconcile(context.Background(), env))
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "diverge-gateway", Namespace: "default"}, updatedGW))
	assert.Equal(t, "letsencrypt-prod", updatedGW.GetAnnotations()["cert-manager.io/cluster-issuer"])

	// Verify cert-manager Certificate resource was reconciled for the preview hostname
	cert := &unstructured.Unstructured{}
	cert.SetAPIVersion("cert-manager.io/v1")
	cert.SetKind("Certificate")
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "pr-42-tls", Namespace: "default"}, cert))
	dnsNames, _, _ := unstructured.NestedSlice(cert.Object, "spec", "dnsNames")
	assert.Equal(t, []interface{}{"pr-42.preview.example.com"}, dnsNames)
	issuerName, _, _ := unstructured.NestedString(cert.Object, "spec", "issuerRef", "name")
	issuerKind, _, _ := unstructured.NestedString(cert.Object, "spec", "issuerRef", "kind")
	assert.Equal(t, "letsencrypt-prod", issuerName)
	assert.Equal(t, "ClusterIssuer", issuerKind)

	// Update existing route with custom external-dns-hostname override and verify both spec.hostnames and annotation
	env.Annotations[AnnotationExternalDNSHostname] = "custom.preview.example.com"
	require.NoError(t, r.Reconcile(context.Background(), env))

	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "pr-42-web", Namespace: "default"}, u))
	assert.Equal(t, "custom.preview.example.com", u.GetAnnotations()["external-dns.alpha.kubernetes.io/hostname"])
	routeHostnames, _, _ := unstructured.NestedSlice(u.Object, "spec", "hostnames")
	assert.Equal(t, []interface{}{"pr-42.preview.example.com", "custom.preview.example.com"}, routeHostnames)

	// Add an unrelated user annotation on the HTTPRoute, then remove external-dns annotations from env
	existingAnn := u.GetAnnotations()
	existingAnn["example.com/custom"] = "keep"
	u.SetAnnotations(existingAnn)
	require.NoError(t, c.Update(context.Background(), u))

	delete(env.Annotations, AnnotationExternalDNSHostname)
	delete(env.Annotations, AnnotationExternalDNS)
	delete(env.Annotations, "external-dns.alpha.kubernetes.io/ttl")
	require.NoError(t, r.Reconcile(context.Background(), env))

	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "pr-42-web", Namespace: "default"}, u))
	assert.NotContains(t, u.GetAnnotations(), "external-dns.alpha.kubernetes.io/hostname", "stale external-dns hostname annotation should be removed")
	assert.NotContains(t, u.GetAnnotations(), "external-dns.alpha.kubernetes.io/ttl", "stale external-dns ttl annotation should be removed")
	assert.Equal(t, "keep", u.GetAnnotations()["example.com/custom"], "unrelated user annotations should be preserved")
}

func TestGatewayRouter_Reconcile_ServiceConfigFallbackAndDefaultGatewayLookup(t *testing.T) {
	gw := &unstructured.Unstructured{}
	gw.SetAPIVersion("gateway.networking.k8s.io/v1")
	gw.SetKind("Gateway")
	gw.SetName("diverge-gateway")
	gw.SetNamespace("default")

	c := fake.NewClientBuilder().WithObjects(gw).Build()
	r := &GatewayRouter{Client: c}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mesh-env",
			Namespace: "team-orders",
		},
		Spec: v1alpha1.EnvironmentSpec{
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				ServiceName: "orders-svc",
				Port:        5678,
				Image:       "hashicorp/http-echo:1.0.0",
			},
		},
	}

	require.NoError(t, r.Reconcile(context.Background(), env))

	// North-south HTTPRoute derived from ServiceConfig.ServiceName and bound to default/diverge-gateway
	edgeRoute := &unstructured.Unstructured{}
	edgeRoute.SetAPIVersion("gateway.networking.k8s.io/v1")
	edgeRoute.SetKind("HTTPRoute")
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "mesh-env-orders-svc", Namespace: "team-orders"}, edgeRoute))
	parents, _, _ := unstructured.NestedSlice(edgeRoute.Object, "spec", "parentRefs")
	require.Len(t, parents, 1)
	assert.Equal(t, "default", parents[0].(map[string]interface{})["namespace"])

	// East-west GAMMA mesh HTTPRoute targeting Service/orders-svc
	meshRoute := &unstructured.Unstructured{}
	meshRoute.SetAPIVersion("gateway.networking.k8s.io/v1")
	meshRoute.SetKind("HTTPRoute")
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "mesh-env-orders-svc-mesh", Namespace: "team-orders"}, meshRoute))
	meshParents, _, _ := unstructured.NestedSlice(meshRoute.Object, "spec", "parentRefs")
	require.Len(t, meshParents, 1)
	assert.Equal(t, "Service", meshParents[0].(map[string]interface{})["kind"])
	assert.Equal(t, "orders-svc", meshParents[0].(map[string]interface{})["name"])
	assert.Equal(t, int64(5678), meshParents[0].(map[string]interface{})["port"])
}

func TestGatewayRouter_DefaultGatewayTLSAndDiscoverySafety(t *testing.T) {
	t.Run("reconciles and tears down Certificate in resolved default Gateway namespace", func(t *testing.T) {
		gw := &unstructured.Unstructured{}
		gw.SetAPIVersion("gateway.networking.k8s.io/v1")
		gw.SetKind("Gateway")
		gw.SetName("public")
		gw.SetNamespace("default")

		c := fake.NewClientBuilder().WithObjects(gw).Build()
		r := &GatewayRouter{Client: c}

		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mesh-env",
				Namespace: "team-orders",
				Annotations: map[string]string{
					AnnotationClusterIssuer: "letsencrypt-prod",
				},
			},
			Spec: v1alpha1.EnvironmentSpec{
				Routing: v1alpha1.EnvironmentRouting{
					Mode:       "subdomain",
					BaseDomain: "preview.example.com",
				},
				ServiceConfig: &v1alpha1.ServicePreviewConfig{
					ServiceName: "orders-svc",
					ParentRef:   "public",
					Port:        5678,
				},
			},
		}

		require.NoError(t, r.Reconcile(context.Background(), env))

		edgeRoute := &unstructured.Unstructured{}
		edgeRoute.SetAPIVersion("gateway.networking.k8s.io/v1")
		edgeRoute.SetKind("HTTPRoute")
		require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "mesh-env-orders-svc", Namespace: "team-orders"}, edgeRoute))
		parents, _, _ := unstructured.NestedSlice(edgeRoute.Object, "spec", "parentRefs")
		require.Len(t, parents, 1)
		assert.Equal(t, "public", parents[0].(map[string]interface{})["name"])
		assert.Equal(t, "default", parents[0].(map[string]interface{})["namespace"])
		assert.Nil(t, parents[0].(map[string]interface{})["kind"])

		cert := &unstructured.Unstructured{}
		cert.SetAPIVersion("cert-manager.io/v1")
		cert.SetKind("Certificate")
		require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "team-orders-mesh-env-tls", Namespace: "default"}, cert))
		assert.Equal(t, "team-orders", cert.GetLabels()["divergedev.com/environment-namespace"])

		require.NoError(t, r.Teardown(context.Background(), env))
		err := c.Get(context.Background(), client.ObjectKey{Name: "team-orders-mesh-env-tls", Namespace: "default"}, cert)
		assert.Error(t, err, "Certificate in default namespace should be cleaned up on Teardown")
	})

	t.Run("isolates cross-namespace Certificates across source namespaces sharing env name", func(t *testing.T) {
		gw := &unstructured.Unstructured{}
		gw.SetAPIVersion("gateway.networking.k8s.io/v1")
		gw.SetKind("Gateway")
		gw.SetName("public")
		gw.SetNamespace("default")

		c := fake.NewClientBuilder().WithObjects(gw).Build()
		r := &GatewayRouter{Client: c}

		makeEnv := func(ns, host string) *v1alpha1.Environment {
			return &v1alpha1.Environment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pr-42",
					Namespace: ns,
					Annotations: map[string]string{
						AnnotationClusterIssuer: "letsencrypt-prod",
					},
				},
				Spec: v1alpha1.EnvironmentSpec{
					Routing: v1alpha1.EnvironmentRouting{
						Mode:       "subdomain",
						BaseDomain: host,
					},
					ServiceConfig: &v1alpha1.ServicePreviewConfig{
						ServiceName: "orders-svc",
						ParentRef:   "public",
						Port:        5678,
					},
				},
			}
		}

		envA := makeEnv("team-a", "a.preview.example.com")
		envB := makeEnv("team-b", "b.preview.example.com")
		require.NoError(t, r.Reconcile(context.Background(), envA))
		require.NoError(t, r.Reconcile(context.Background(), envB))

		certA := &unstructured.Unstructured{}
		certA.SetAPIVersion("cert-manager.io/v1")
		certA.SetKind("Certificate")
		require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "team-a-pr-42-tls", Namespace: "default"}, certA))

		certB := &unstructured.Unstructured{}
		certB.SetAPIVersion("cert-manager.io/v1")
		certB.SetKind("Certificate")
		require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "team-b-pr-42-tls", Namespace: "default"}, certB))

		require.NoError(t, r.Teardown(context.Background(), envA))
		assert.True(t, apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKey{Name: "team-a-pr-42-tls", Namespace: "default"}, certA)))
		require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "team-b-pr-42-tls", Namespace: "default"}, certB), "team-b Certificate must remain intact")
	})

	t.Run("resolves baseline Service port for GAMMA parentRef when different from preview container port", func(t *testing.T) {
		baselineSvc := &unstructured.Unstructured{}
		baselineSvc.SetAPIVersion("v1")
		baselineSvc.SetKind("Service")
		baselineSvc.SetName("orders-svc")
		baselineSvc.SetNamespace("team-orders")
		baselineSvc.Object["spec"] = map[string]interface{}{
			"ports": []interface{}{
				map[string]interface{}{
					"port":       int64(80),
					"targetPort": int64(8080),
				},
			},
		}

		c := fake.NewClientBuilder().WithObjects(baselineSvc).Build()
		r := &GatewayRouter{Client: c}

		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mesh-port-env",
				Namespace: "team-orders",
			},
			Spec: v1alpha1.EnvironmentSpec{
				ServiceConfig: &v1alpha1.ServicePreviewConfig{
					ServiceName: "orders-svc",
					Port:        8080,
				},
			},
		}

		require.NoError(t, r.Reconcile(context.Background(), env))

		meshRoute := &unstructured.Unstructured{}
		meshRoute.SetAPIVersion("gateway.networking.k8s.io/v1")
		meshRoute.SetKind("HTTPRoute")
		require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "mesh-port-env-orders-svc-mesh", Namespace: "team-orders"}, meshRoute))

		parents, _, _ := unstructured.NestedSlice(meshRoute.Object, "spec", "parentRefs")
		require.Len(t, parents, 1)
		assert.Equal(t, int64(80), parents[0].(map[string]interface{})["port"])

		rules, _, _ := unstructured.NestedSlice(meshRoute.Object, "spec", "rules")
		require.Len(t, rules, 2, "GAMMA Service route must include preview header rule and baseline Service catch-all fallback rule")
		backends, _, _ := unstructured.NestedSlice(rules[0].(map[string]interface{}), "backendRefs")
		assert.Equal(t, int64(8080), backends[0].(map[string]interface{})["port"])
		fallbackBackends, _, _ := unstructured.NestedSlice(rules[1].(map[string]interface{}), "backendRefs")
		assert.Equal(t, "orders-svc", fallbackBackends[0].(map[string]interface{})["name"])
		assert.Equal(t, int64(80), fallbackBackends[0].(map[string]interface{})["port"])
	})

	t.Run("preserves existing Gateway route when default Gateway lookup returns Forbidden", func(t *testing.T) {
		gw := &unstructured.Unstructured{}
		gw.SetAPIVersion("gateway.networking.k8s.io/v1")
		gw.SetKind("Gateway")
		gw.SetName("public")
		gw.SetNamespace("default")

		forbidDefaultGW := false
		c := fake.NewClientBuilder().WithObjects(gw).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if forbidDefaultGW && obj.GetObjectKind().GroupVersionKind().Kind == "Gateway" && key.Namespace == "default" {
					return apierrors.NewForbidden(schema.GroupResource{Group: "gateway.networking.k8s.io", Resource: "gateways"}, key.Name, errors.New("forbidden"))
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()
		r := &GatewayRouter{Client: c}

		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mesh-env",
				Namespace: "team-orders",
			},
			Spec: v1alpha1.EnvironmentSpec{
				Deploy: v1alpha1.EnvironmentDeploy{ChangedServices: []string{"orders"}},
				ServiceConfig: &v1alpha1.ServicePreviewConfig{
					ParentRef: "public",
					Port:      5678,
				},
			},
		}

		require.NoError(t, r.Reconcile(context.Background(), env))

		forbidDefaultGW = true
		require.NoError(t, r.Reconcile(context.Background(), env))

		edgeRoute := &unstructured.Unstructured{}
		edgeRoute.SetAPIVersion("gateway.networking.k8s.io/v1")
		edgeRoute.SetKind("HTTPRoute")
		require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "mesh-env-orders", Namespace: "team-orders"}, edgeRoute))
		parents, _, _ := unstructured.NestedSlice(edgeRoute.Object, "spec", "parentRefs")
		require.Len(t, parents, 1)
		assert.Nil(t, parents[0].(map[string]interface{})["kind"], "existing Gateway parentRef must not flip to Service on Forbidden")
		assert.Equal(t, "default", parents[0].(map[string]interface{})["namespace"])
	})

	t.Run("propagates Gateway discovery error on Teardown retry after routes are deleted", func(t *testing.T) {
		gw := &unstructured.Unstructured{}
		gw.SetAPIVersion("gateway.networking.k8s.io/v1")
		gw.SetKind("Gateway")
		gw.SetName("diverge-gateway")
		gw.SetNamespace("default")

		failGatewayLookup := false
		c := fake.NewClientBuilder().WithObjects(gw).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if failGatewayLookup && obj.GetObjectKind().GroupVersionKind().Kind == "Gateway" {
					return errors.New("transient apiserver timeout")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()
		r := &GatewayRouter{Client: c}

		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "retry-env",
				Namespace: "team-orders",
			},
			Spec: v1alpha1.EnvironmentSpec{
				Deploy: v1alpha1.EnvironmentDeploy{ChangedServices: []string{"orders"}},
			},
		}

		// Simulate retry where routes were already removed in a prior partial teardown
		failGatewayLookup = true
		err := r.Teardown(context.Background(), env)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "transient apiserver timeout")
	})

	t.Run("preserves local Service route when unqualified ParentRef matches both local Service and default Gateway", func(t *testing.T) {
		gw := &unstructured.Unstructured{}
		gw.SetAPIVersion("gateway.networking.k8s.io/v1")
		gw.SetKind("Gateway")
		gw.SetName("public")
		gw.SetNamespace("default")

		svc := &unstructured.Unstructured{}
		svc.SetAPIVersion("v1")
		svc.SetKind("Service")
		svc.SetName("public")
		svc.SetNamespace("team-orders")

		c := fake.NewClientBuilder().WithObjects(gw, svc).Build()
		r := &GatewayRouter{Client: c}

		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mesh-env",
				Namespace: "team-orders",
			},
			Spec: v1alpha1.EnvironmentSpec{
				Deploy: v1alpha1.EnvironmentDeploy{
					ChangedServices: []string{"orders"},
				},
				ServiceConfig: &v1alpha1.ServicePreviewConfig{
					ParentRef: "public",
					Port:      5678,
				},
			},
		}

		require.NoError(t, r.Reconcile(context.Background(), env))

		route := &unstructured.Unstructured{}
		route.SetAPIVersion("gateway.networking.k8s.io/v1")
		route.SetKind("HTTPRoute")
		require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "mesh-env-orders", Namespace: "team-orders"}, route))
		parents, _, _ := unstructured.NestedSlice(route.Object, "spec", "parentRefs")
		require.Len(t, parents, 1)
		assert.Equal(t, "Service", parents[0].(map[string]interface{})["kind"])
		assert.Nil(t, parents[0].(map[string]interface{})["namespace"])
	})

	t.Run("propagates transient Gateway lookup error without overwriting existing parentRef.namespace", func(t *testing.T) {
		gw := &unstructured.Unstructured{}
		gw.SetAPIVersion("gateway.networking.k8s.io/v1")
		gw.SetKind("Gateway")
		gw.SetName("diverge-gateway")
		gw.SetNamespace("default")

		failGatewayLookup := false
		c := fake.NewClientBuilder().WithObjects(gw).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if failGatewayLookup && obj.GetObjectKind().GroupVersionKind().Kind == "Gateway" {
					return errors.New("transient apiserver timeout")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()
		r := &GatewayRouter{Client: c}

		env := &v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mesh-env",
				Namespace: "team-orders",
			},
			Spec: v1alpha1.EnvironmentSpec{
				Deploy: v1alpha1.EnvironmentDeploy{
					ChangedServices: []string{"orders"},
				},
			},
		}

		require.NoError(t, r.Reconcile(context.Background(), env))

		failGatewayLookup = true
		err := r.Reconcile(context.Background(), env)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "transient apiserver timeout")

		edgeRoute := &unstructured.Unstructured{}
		edgeRoute.SetAPIVersion("gateway.networking.k8s.io/v1")
		edgeRoute.SetKind("HTTPRoute")
		require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "mesh-env-orders", Namespace: "team-orders"}, edgeRoute))
		parents, _, _ := unstructured.NestedSlice(edgeRoute.Object, "spec", "parentRefs")
		require.Len(t, parents, 1)
		assert.Equal(t, "default", parents[0].(map[string]interface{})["namespace"])
	})
}

func TestGatewayRouter_MultiClusterSpokeReconcileAndTeardown(t *testing.T) {
	ctx := context.Background()
	hubClient := fake.NewClientBuilder().Build()
	spokeClient := fake.NewClientBuilder().Build()

	r := &GatewayRouter{
		Client: hubClient,
		ClusterClients: &multicluster.StaticResolver{
			Hub: &multicluster.Target{Name: "local", IsRemote: false, Client: hubClient},
			Spokes: map[string]*multicluster.Target{
				"eu-spoke": {Name: "eu-spoke", IsRemote: true, Client: spokeClient},
			},
		},
	}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pr-77",
			Namespace: "checkout",
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"api"},
				ClusterRef: &v1alpha1.ClusterTargetRef{
					Name:                "eu-spoke",
					KubeconfigSecretRef: &v1alpha1.SecretRef{Name: "eu-kubeconfig"},
				},
			},
		},
	}

	require.NoError(t, r.Reconcile(ctx, env))

	hubRoute := &unstructured.Unstructured{}
	hubRoute.SetAPIVersion("gateway.networking.k8s.io/v1")
	hubRoute.SetKind("HTTPRoute")
	assert.True(t, apierrors.IsNotFound(hubClient.Get(ctx, client.ObjectKey{Name: "pr-77-api", Namespace: "checkout"}, hubRoute)))

	spokeRoute := &unstructured.Unstructured{}
	spokeRoute.SetAPIVersion("gateway.networking.k8s.io/v1")
	spokeRoute.SetKind("HTTPRoute")
	require.NoError(t, spokeClient.Get(ctx, client.ObjectKey{Name: "pr-77-api", Namespace: "checkout"}, spokeRoute))

	require.NoError(t, r.Teardown(ctx, env))
	assert.True(t, apierrors.IsNotFound(spokeClient.Get(ctx, client.ObjectKey{Name: "pr-77-api", Namespace: "checkout"}, spokeRoute)))
}

func TestGatewayRouter_Reconcile_PreviewGroupMemberKeepsHeader(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pg-demo-web",
			Namespace: "default",
			Labels:    map[string]string{LabelPreviewGroup: "demo"},
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"web"},
			},
			Routing: v1alpha1.EnvironmentRouting{
				HeaderKey:   "x-diverge-env",
				HeaderValue: "demo",
			},
		},
	}

	require.NoError(t, r.Reconcile(context.Background(), env))

	u := &unstructured.Unstructured{}
	u.SetAPIVersion("gateway.networking.k8s.io/v1")
	u.SetKind("HTTPRoute")
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "pg-demo-web-web", Namespace: "default"}, u))

	rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
	require.Len(t, rules, 1)
	filters, _, _ := unstructured.NestedSlice(rules[0].(map[string]interface{}), "filters")
	for _, f := range filters {
		removes, _, _ := unstructured.NestedStringSlice(f.(map[string]interface{}), "requestHeaderModifier", "remove")
		assert.NotContains(t, removes, "x-diverge-env", "a group member must receive the header so its downstream calls can carry it")
	}
}
