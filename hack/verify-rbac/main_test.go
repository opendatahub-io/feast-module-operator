package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
)

func TestManifestFetchTargets(t *testing.T) {
	for _, tc := range []struct {
		target     string
		feast, dch bool
	}{
		{target: "get-manifests", feast: true},
		{target: "get-dch-manifests", dch: true},
		{target: "get-all-manifests", feast: true, dch: true},
	} {
		t.Run(tc.target, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "make", "--no-print-directory", "--dry-run", tc.target)
			cmd.Dir = filepath.Join("..", "..")
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
			require.Equal(t, tc.feast, strings.Contains(string(output), "./hack/scripts/get-manifests.sh"), "%s", output)
			require.Equal(t, tc.dch, strings.Contains(string(output), "./hack/scripts/get-dch-manifests.sh"), "%s", output)
		})
	}
}

func TestDCHPermissionsStayOnControllerServiceAccount(t *testing.T) {
	root := filepath.Join("..", "..")
	module, err := loadClusterRole(filepath.Join(root, "config", "rbac", "role.yaml"))
	require.NoError(t, err)
	chart, err := loadClusterRoleByName(filepath.Join(root, "config", "chart", "templates",
		"rbac.authorization.k8s.io_v1_clusterrole.yaml"), "opendatahub-feast-manager-role")
	require.NoError(t, err)
	controller, err := loadClusterRole(filepath.Join(root, "config", "manifests", "dataconnecthub", "rbac", "role.yaml"))
	require.NoError(t, err)
	for name, role := range map[string]*rbacv1.ClusterRole{"source": module, "chart": chart} {
		t.Run(name, func(t *testing.T) {
			granted := extractPermissions(role)
			for _, verb := range []string{"get", "list"} {
				require.True(t, permissionCovered(granted, permission{
					APIGroup: "dataconnecthub.opendatahub.io", Resource: "dataconnectservices", Verb: verb,
				}), "the module must be able to observe DCH cleanup obligations: %s", verb)
			}
			require.False(t, permissionCovered(granted, permission{
				APIGroup: "dataconnecthub.opendatahub.io", Resource: "dataconnectservices", Verb: "watch",
			}), "module removal polls DCH cleanup and does not watch application CRs")
			for _, resource := range []string{"secrets", "dataconnectservices"} {
				for _, verb := range []string{"create", "delete", "patch", "update"} {
					apiGroup := ""
					if resource == "dataconnectservices" {
						apiGroup = "dataconnecthub.opendatahub.io"
					}
					require.False(t, permissionCovered(granted, permission{
						APIGroup: apiGroup, Resource: resource, Verb: verb,
					}), "module manager must not mutate %s: %s", resource, verb)
				}
			}
			for _, verb := range []string{"create", "patch"} {
				require.False(t, permissionCovered(granted, permission{
					APIGroup: "events.k8s.io", Resource: "events", Verb: verb,
				}), "DCH warning Event permissions belong to the DCH controller service account")
			}
			for _, resource := range []string{"dataconnectservices/finalizers", "dataconnectservices/status"} {
				require.False(t, permissionCovered(granted, permission{
					APIGroup: "dataconnecthub.opendatahub.io", Resource: resource, Verb: "update",
				}), "module manager must not mutate %s", resource)
			}
			require.True(t, permissionCovered(granted, permission{
				APIGroup: "rbac.authorization.k8s.io", Resource: "clusterroles", Verb: "bind", ResourceName: "dc-controller-manager-role",
			}), "module manager must bind only the DCH controller role it installs")
			require.True(t, permissionCovered(granted, permission{
				APIGroup: "rbac.authorization.k8s.io", Resource: "clusterroles", Verb: "escalate", ResourceName: "dc-controller-manager-role",
			}), "module manager must escalate only the DCH controller role it installs")
			for _, name := range []string{"dc-controller-dataconnecthub-admin-role", "dc-controller-dataconnecthub-editor-role", "dc-controller-dataconnecthub-viewer-role"} {
				require.True(t, permissionCovered(granted, permission{
					APIGroup: "rbac.authorization.k8s.io", Resource: "clusterroles", Verb: "escalate", ResourceName: name,
				}), "module manager must escalate the bundled DCH user role it installs: %s", name)
				require.False(t, permissionCovered(granted, permission{
					APIGroup: "rbac.authorization.k8s.io", Resource: "clusterroles", Verb: "bind", ResourceName: name,
				}), "module manager must not bind the bundled DCH user role: %s", name)
			}
			allowedEscalations := []string{"dc-controller-manager-role", "dc-controller-dataconnecthub-admin-role", "dc-controller-dataconnecthub-editor-role", "dc-controller-dataconnecthub-viewer-role"}
			for p := range granted {
				if p.APIGroup == "rbac.authorization.k8s.io" && p.Resource == "clusterroles" && p.Verb == "escalate" {
					require.Contains(t, allowedEscalations, p.ResourceName, "escalate must stay limited to the named DCH roles")
				}
			}
		})
	}
	// Keep the module's existing named-bind regression separate from DCH's
	// controller permissions; upstream DCH removed its explicit bind grants.
	for _, role := range []*rbacv1.ClusterRole{module, chart} {
		granted := extractPermissions(role)
		for _, name := range []string{"dch-flight-service-secret-access", "dch-read", "dch-read-write", "dch-rest-service-secret-access"} {
			require.True(t, permissionCovered(granted, permission{
				APIGroup: "rbac.authorization.k8s.io", Resource: "clusterroles", Verb: "bind", ResourceName: name,
			}), name)
		}
		for p := range granted {
			if p.Resource == "clusterroles" && p.Verb == "bind" {
				require.NotEmpty(t, p.ResourceName, "bind grants must remain limited to named roles")
			}
		}
	}

	controllerPerms := extractPermissions(controller)
	for _, permission := range []permission{
		{APIGroup: "", Resource: "secrets", Verb: "create"},
		{APIGroup: "", Resource: "secrets", Verb: "delete"},
		{APIGroup: "", Resource: "secrets", Verb: "get"},
		{APIGroup: "", Resource: "secrets", Verb: "list"},
		{APIGroup: "", Resource: "secrets", Verb: "patch"},
		{APIGroup: "", Resource: "secrets", Verb: "watch"},
		{APIGroup: "dataconnecthub.opendatahub.io", Resource: "dataconnectservices", Verb: "get"},
		{APIGroup: "dataconnecthub.opendatahub.io", Resource: "dataconnectservices", Verb: "list"},
		{APIGroup: "dataconnecthub.opendatahub.io", Resource: "dataconnectservices", Verb: "watch"},
		{APIGroup: "dataconnecthub.opendatahub.io", Resource: "dataconnectservices", Verb: "update"},
		{APIGroup: "dataconnecthub.opendatahub.io", Resource: "dataconnectservices/status", Verb: "update"},
		{APIGroup: "dataconnecthub.opendatahub.io", Resource: "dataconnectservices/finalizers", Verb: "update"},
		{APIGroup: "dataconnecthub.opendatahub.io", Resource: "initdataconnectiontypes", Verb: "create"},
		{APIGroup: "dataconnecthub.opendatahub.io", Resource: "initdataconnectiontypes", Verb: "delete"},
	} {
		require.True(t, permissionCovered(controllerPerms, permission), "DCH controller RBAC must retain %s", permission.String())
	}
	require.False(t, permissionCovered(controllerPerms, permission{
		APIGroup: "", Resource: "secrets", Verb: "update",
	}), "DCH controller must not have unused secret update permission")
	for _, verb := range []string{"create", "patch", "delete"} {
		require.False(t, permissionCovered(controllerPerms, permission{
			APIGroup: "dataconnecthub.opendatahub.io", Resource: "dataconnectservices", Verb: verb,
		}), "DCH controller RBAC must not grant unused %s on DataConnectService", verb)
	}
	require.False(t, permissionCovered(controllerPerms, permission{
		APIGroup: "dataconnecthub.opendatahub.io", Resource: "dataconnectservices/status", Verb: "patch",
	}), "DCH controller updates status without patch permission")
}

func TestPermissionCoveredResourceNames(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		grantedNames, requiredNames []string
		want                        bool
	}{
		{name: "unrelated role bind is not sufficient", grantedNames: []string{"system:auth-delegator"}, requiredNames: []string{"dch-read"}},
		{name: "all named roles must be covered", grantedNames: []string{"dch-read"}, requiredNames: []string{"dch-read", "dch-read-write"}},
		{name: "matching named roles", grantedNames: []string{"dch-read", "dch-read-write"}, requiredNames: []string{"dch-read"}, want: true},
		{name: "unscoped grant covers named roles", requiredNames: []string{"dch-read", "dch-read-write"}, want: true},
		{name: "named grant does not cover unscoped access", grantedNames: []string{"dch-read"}},
		{name: "resource name star is literal", grantedNames: []string{"*"}, requiredNames: []string{"dch-read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			role := func(names []string) *rbacv1.ClusterRole {
				return &rbacv1.ClusterRole{Rules: []rbacv1.PolicyRule{{
					APIGroups: []string{"rbac.authorization.k8s.io"}, Resources: []string{"clusterroles"},
					Verbs: []string{"bind"}, ResourceNames: names,
				}}}
			}
			granted := extractPermissions(role(tc.grantedNames))
			covered := true
			for required := range extractPermissions(role(tc.requiredNames)) {
				covered = covered && permissionCovered(granted, required)
			}
			require.Equal(t, tc.want, covered)
		})
	}
}
