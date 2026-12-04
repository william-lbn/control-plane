package control

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/william-lbn/control-plane/api/internal/adapter"
	"github.com/william-lbn/control-plane/api/internal/functionsql"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func pgLiteral(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }

type dataAPIPrerequisiteError struct{ code, message string }

func (e dataAPIPrerequisiteError) Error() string { return e.message }
func dataAPIGuardSchema(branch string) string {
	return "control_da_" + strings.TrimPrefix(branch, "br_")
}

func (s *server) dataAPIConnection(ctx context.Context, p dataAPIPayload) (*pgx.Conn, error) {
	// The standalone gateway can read only explicitly named credential
	// Secrets and its own metadata projection. The DSGA connection requires
	// privileged creation receipts, VM and selection observations.
	if s.processRole != roleStorageGateway {
		runtime, err := s.dsgaEndpointRuntime(ctx, p.ProjectID, p.EndpointID)
		if err != nil {
			return nil, err
		}
		if runtime != nil {
			return s.dsgaBackendConnection(ctx, runtime, p.BranchID, p.Spec.Database)
		}
	}
	secret, err := s.kube.request(ctx, http.MethodGet, s.kube.path("secret", kubeName(p.EndpointID)+"-credentials"), nil)
	if err != nil || !owned(secret, p.ProjectID, p.EndpointID) {
		return nil, errors.New("Data API writer credential ownership mismatch")
	}
	password, err := secretText(secret, "probePassword")
	if err != nil {
		return nil, err
	}
	return connectSQL(ctx, s.proxyHost, s.proxyPort, "control_probe", password, p.Spec.Database, selector(p.EndpointID))
}

func (s *server) dsgaBackendConnection(ctx context.Context, runtime *dsgaEndpointRuntime, branch, database string) (*pgx.Conn, error) {
	if runtime.Payload.EndpointType != "read_write" || runtime.Payload.BranchID != branch {
		return nil, errDSGACreationIdentity
	}
	clients, vm, _, _, err := s.readDSGABoundSelection(ctx, runtime)
	if err != nil {
		return nil, err
	}
	secret, err := clients.CoreV1().Secrets(vm.Namespace).Get(ctx, vm.Name+"-credentials", metav1.GetOptions{})
	if err != nil {
		return nil, errDSGACredentialSource
	}
	password, err := readDSGABoundProbePassword(secret, runtime)
	if err != nil {
		return nil, err
	}
	conn, err := connectSQL(ctx, s.proxyHost, s.proxyPort, "control_probe", password, database, selector(runtime.Payload.EndpointID))
	if err != nil {
		return nil, err
	}
	var tenant, timeline string
	var replica bool
	if err = conn.QueryRow(ctx, `SELECT current_setting('neon.tenant_id'), current_setting('neon.timeline_id'), pg_is_in_recovery()`).Scan(&tenant, &timeline, &replica); err != nil ||
		tenant != runtime.Payload.TenantID || timeline != runtime.Payload.TimelineID || replica {
		conn.Close(context.Background())
		return nil, errDSGACreationIdentity
	}
	_, latest, _, _, err := s.readDSGABoundSelection(ctx, runtime)
	if err != nil || latest.UID != vm.UID || latest.Status.PodName != vm.Status.PodName {
		conn.Close(context.Background())
		return nil, errDSGACreationIdentity
	}
	return conn, nil
}

func (s *server) applyDataAPISQL(ctx context.Context, p dataAPIPayload, authorize func(context.Context) error) error {
	release, err := s.acquireProbeGate(ctx, p.EndpointID, true)
	if err != nil {
		return err
	}
	defer release()
	secret, err := s.dataAPISecret(ctx, p)
	if err != nil {
		return err
	}
	verifier, err := secretText(secret, "verifier")
	if err != nil {
		return err
	}
	runtime, err := s.dsgaEndpointRuntime(ctx, p.ProjectID, p.EndpointID)
	if err != nil {
		return err
	}
	conn, err := s.dataAPIConnection(ctx, p)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if runtime != nil {
		if err := verifyDataAPIDelegation(ctx, conn); err != nil {
			return err
		}
		if err := s.reconcileDSGAServiceLogin(ctx, runtime, dataAPILoginRequest(p, &verifier), authorize); err != nil {
			return err
		}
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return sqlExecutionError{"query", err}
	}
	defer tx.Rollback(ctx)
	if err = applyDataAPIInstallationTx(ctx, tx, p, verifier, runtime != nil); err != nil {
		return err
	}
	if err = authorize(ctx); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return sqlExecutionError{"query", err}
	}
	return nil
}

type dataAPIDelegationReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func verifyDataAPIDelegation(ctx context.Context, db dataAPIDelegationReader) error {
	var granted bool
	if err := db.QueryRow(ctx, `SELECT has_database_privilege(current_user,current_database(),'CREATE') AND has_database_privilege(current_user,current_database(),'CONNECT WITH GRANT OPTION')`).Scan(&granted); err != nil {
		return sqlExecutionError{"query", err}
	}
	if !granted {
		return dataAPIPrerequisiteError{"data_api_database_grant_required", "Database owner must grant CREATE and CONNECT WITH GRANT OPTION to control_probe before enabling Data API"}
	}
	return nil
}

func applyDataAPISQLTx(ctx context.Context, tx pgx.Tx, p dataAPIPayload, verifier string) error {
	return applyDataAPIInstallationTx(ctx, tx, p, verifier, false)
}

func applyDataAPIInstallationTx(ctx context.Context, tx pgx.Tx, p dataAPIPayload, verifier string, nativeLogin bool) error {
	var err error
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,922741))`, p.BranchID); err != nil {
		return sqlExecutionError{"query", err}
	}
	if err = verifyDataAPIDelegation(ctx, tx); err != nil {
		return err
	}
	marker := "neon-control:data-api:" + p.ProjectID + ":" + p.BranchID
	login, role := dataAPILogin(p.BranchID), dataAPIRole(p.BranchID)
	for _, name := range []string{login, role} {
		var comment string
		e := tx.QueryRow(ctx, `SELECT COALESCE(shobj_description(oid,'pg_authid'),'') FROM pg_roles WHERE rolname=$1`, name).Scan(&comment)
		if e != nil && !isNoRows(e) {
			return sqlExecutionError{"query", e}
		}
		if e == nil && comment != marker {
			return errors.New("Data API role ownership conflict")
		}
		if isNoRows(e) {
			if nativeLogin {
				return errors.New("Data API native role is unavailable")
			}
			if _, err = tx.Exec(ctx, "CREATE ROLE "+pgQuote(name)+" NOLOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS"); err != nil {
				return sqlExecutionError{"query", err}
			}
			if _, err = tx.Exec(ctx, "COMMENT ON ROLE "+pgQuote(name)+" IS "+pgLiteral(marker)); err != nil {
				return sqlExecutionError{"query", err}
			}
		}
	}
	if !nativeLogin {
		if _, err = tx.Exec(ctx, "ALTER ROLE "+pgQuote(login)+" LOGIN PASSWORD "+pgLiteral(verifier)+" CONNECTION LIMIT 4"); err != nil {
			return sqlExecutionError{"query", err}
		}
		// The pinned pool does not guarantee prompt physical disconnect while no
		// requests arrive. Apply a server-side timeout only to our owned service
		// login. PostgreSQL preserves active queries and idle transactions; neither
		// user roles nor cluster defaults change. Real pool reconnection is a CI gate.
		if _, err = tx.Exec(ctx, "ALTER ROLE "+pgQuote(login)+" SET idle_session_timeout = '5s'"); err != nil {
			return sqlExecutionError{"query", err}
		}
		if _, err = tx.Exec(ctx, "GRANT "+pgQuote(role)+" TO "+pgQuote(login)+" WITH INHERIT FALSE, SET TRUE"); err != nil {
			return sqlExecutionError{"query", err}
		}
	}
	var schemaExists bool
	var unsafe, tables, functions int
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_namespace WHERE nspname=$1)`, p.Spec.Schema).Scan(&schemaExists); err != nil {
		return sqlExecutionError{"query", err}
	}
	if !schemaExists {
		return errors.New("application schema does not exist")
	}
	if err = tx.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE relkind<>'r' OR NOT relrowsecurity OR NOT relforcerowsecurity OR pg_get_userbyid(relowner)=ANY($2::text[]))
        FROM pg_class WHERE relnamespace=(SELECT oid FROM pg_namespace WHERE nspname=$1) AND relkind IN ('r','v','m','f','p')`, p.Spec.Schema, []string{login, role}).Scan(&tables, &unsafe); err != nil {
		return sqlExecutionError{"query", err}
	}
	if tables == 0 || unsafe != 0 {
		return errors.New("every exposed table must enable and force RLS; views and foreign/partitioned tables require a separate Driver gate")
	}
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM pg_proc WHERE pronamespace=(SELECT oid FROM pg_namespace WHERE nspname=$1)`, p.Spec.Schema).Scan(&functions); err != nil {
		return sqlExecutionError{"query", err}
	}
	if functions != 0 {
		return errors.New("exposed RPC functions require a separate privilege review")
	}
	guard := dataAPIGuardSchema(p.BranchID)
	var comment string
	e := tx.QueryRow(ctx, `SELECT COALESCE(obj_description(oid,'pg_namespace'),'') FROM pg_namespace WHERE nspname=$1`, guard).Scan(&comment)
	if e != nil && !isNoRows(e) {
		return sqlExecutionError{"query", e}
	}
	if e == nil && comment != marker {
		return errors.New("Data API guard schema ownership conflict")
	}
	claimsCheck := fmt.Sprintf(`CREATE OR REPLACE FUNCTION %s.check_request() RETURNS void LANGUAGE plpgsql SECURITY INVOKER SET search_path=pg_catalog AS $guard$
DECLARE c jsonb := current_setting('request.jwt.claims',true)::jsonb;
BEGIN
 IF c IS NULL OR c->>'iss' IS DISTINCT FROM 'neon-control-data-api' OR c->>'aud' IS DISTINCT FROM %s OR c->>'branch_id' IS DISTINCT FROM %s OR COALESCE(c->>'sub','')='' THEN
   RAISE EXCEPTION 'invalid delegated identity' USING ERRCODE='42501';
 END IF;
 IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname=current_user AND (rolsuper OR rolbypassrls OR rolcreatedb OR rolcreaterole OR rolreplication))
    OR EXISTS (SELECT 1 FROM pg_class WHERE relnamespace=(SELECT oid FROM pg_namespace WHERE nspname=%s)
      AND relkind IN ('r','v','m','f','p') AND (relkind<>'r' OR NOT relrowsecurity OR NOT relforcerowsecurity OR pg_get_userbyid(relowner)=current_user)) THEN
   RAISE EXCEPTION 'application RLS configuration changed' USING ERRCODE='42501';
 END IF;
END $guard$`, pgQuote(guard), pgLiteral(p.Spec.Audience), pgLiteral(p.BranchID), pgLiteral(p.Spec.Schema))
	statements := []string{
		"CREATE SCHEMA IF NOT EXISTS " + pgQuote(guard), "COMMENT ON SCHEMA " + pgQuote(guard) + " IS " + pgLiteral(marker),
		"REVOKE ALL ON SCHEMA " + pgQuote(guard) + " FROM PUBLIC", claimsCheck,
		"REVOKE ALL ON FUNCTION " + pgQuote(guard) + ".check_request() FROM PUBLIC",
		"GRANT USAGE ON SCHEMA " + pgQuote(guard) + "," + pgQuote(p.Spec.Schema) + " TO " + pgQuote(role),
		"GRANT EXECUTE ON FUNCTION " + pgQuote(guard) + ".check_request() TO " + pgQuote(role),
		"GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA " + pgQuote(p.Spec.Schema) + " TO " + pgQuote(role),
		"GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA " + pgQuote(p.Spec.Schema) + " TO " + pgQuote(role),
	}
	if !nativeLogin {
		statements = append(statements, "GRANT CONNECT ON DATABASE "+pgQuote(p.Spec.Database)+" TO "+pgQuote(login))
	}
	for _, statement := range statements {
		if _, err = tx.Exec(ctx, statement); err != nil {
			return sqlExecutionError{"query", err}
		}
	}
	var valid bool
	err = tx.QueryRow(ctx, `SELECT count(*)=2 AND bool_and(NOT rolsuper AND NOT rolbypassrls AND NOT rolcreatedb AND NOT rolcreaterole AND NOT rolreplication AND NOT rolinherit)
        FROM pg_roles WHERE rolname=ANY($1::text[])`, []string{login, role}).Scan(&valid)
	if err != nil {
		return sqlExecutionError{"query", err}
	}
	if !valid {
		return errors.New("Data API role attributes failed verification")
	}
	var unexpected bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_auth_members WHERE member IN (SELECT oid FROM pg_roles WHERE rolname=ANY($1::text[]))
        AND NOT (member=(SELECT oid FROM pg_roles WHERE rolname=$2) AND roleid=(SELECT oid FROM pg_roles WHERE rolname=$3) AND NOT inherit_option AND set_option AND NOT admin_option))`, []string{login, role}, login, role).Scan(&unexpected)
	if err != nil {
		return sqlExecutionError{"query", err}
	}
	if unexpected {
		return errors.New("unexpected Data API role membership")
	}
	if nativeLogin {
		if err := tx.QueryRow(ctx, `SELECT EXISTS(
            SELECT FROM pg_roles login JOIN pg_auth_members m ON m.member=login.oid
            JOIN pg_roles app ON app.oid=m.roleid
            WHERE login.rolname=$1 AND login.rolcanlogin AND app.rolname=$2 AND NOT app.rolcanlogin
            AND NOT m.inherit_option AND m.set_option AND NOT m.admin_option
            AND has_database_privilege(login.oid,current_database(),'CONNECT'))`, login, role).Scan(&valid); err != nil {
			return sqlExecutionError{"query", err}
		}
		if !valid {
			return errors.New("Data API native role membership is unconfirmed")
		}
	}
	return nil
}

func (s *server) publishDataAPIIdentity(ctx context.Context, p dataAPIPayload, enable bool) error {
	verifier := ""
	if enable {
		secret, err := s.dataAPISecret(ctx, p)
		if err != nil {
			return err
		}
		verifier, err = secretText(secret, "verifier")
		if err != nil {
			return err
		}
	}
	return s.publishBranchServiceIdentity(ctx, p.ProjectID, p.BranchID, p.EndpointID, dataAPILogin(p.BranchID), verifier, enable, nil)
}

func (s *server) publishBranchServiceIdentity(ctx context.Context, project, branch, endpoint, login, verifier string, enable bool,
	authorize func(context.Context, *dsgaEndpointRuntime) error) error {
	runtime, err := s.dsgaEndpointRuntime(ctx, project, endpoint)
	if err != nil {
		return err
	}
	var expectedService string
	if runtime != nil {
		if runtime.Payload.EndpointType != "read_write" || runtime.Payload.BranchID != branch ||
			!dataBranchID.MatchString(branch) ||
			(login != dataAPILogin(branch) && login != managedAuthLogin(branch) && !dsgaRealtimeRole.MatchString(login) &&
				(!strings.HasPrefix(login, "fn_") || !functionDefinitionID.MatchString("fnc_"+strings.TrimPrefix(login, "fn_")))) ||
			(enable && !functionsql.ValidVerifier(verifier)) {
			return errDSGACreationIdentity
		}
		if err = s.db.QueryRow(ctx, `SELECT service_uid FROM dsga_creation_services
		 WHERE operation_id=$1 AND service_kind='postgres' AND vm_uid=$2`, runtime.Operation, runtime.VMUID).Scan(&expectedService); err != nil {
			return err
		}
	}
	return publishBranchServiceRoute(ctx, s.kube, project, branch, endpoint, login, verifier, enable, runtime, expectedService, authorize)
}

func publishBranchServiceRoute(ctx context.Context, kube *kubeClient, project, branch, endpoint, login, verifier string, enable bool,
	runtime *dsgaEndpointRuntime, serviceUID string, authorize func(context.Context, *dsgaEndpointRuntime) error) error {
	if runtime == nil && dsgaRealtimeRole.MatchString(login) {
		return errDSGACreationIdentity
	}
	key := selector(endpoint)
	var registryUID string
	var credentialDigest string
	if runtime != nil {
		var secret core.Secret
		name := kubeName(endpoint) + "-credentials"
		if err := managedSQLRead(kube, ctx, "secret", name, &secret); err != nil {
			return errDSGACredentialSource
		}
		source, err := snapshotDSGACredentials(&secret, runtime.Plan.Namespace, name, project, endpoint)
		if err != nil || source.reference() != runtime.Plan.Credentials {
			return errDSGACredentialSource
		}
		credentialDigest = managedSQLDataDigest(secret.Data)
	}
	for attempt := 0; attempt < 6; attempt++ {
		secret, err := kube.request(ctx, http.MethodGet, kube.path("secret", routesSecret), nil)
		if err != nil {
			return err
		}
		raw, err := secretText(secret, "routes.json")
		if err != nil {
			return err
		}
		routes, err := managedSQLRouteMap([]byte(raw))
		if err != nil {
			return err
		}
		route, err := managedSQLRouteMap(routes[key])
		if err != nil || stringValFromJSON(route["project_id"]) != project || stringValFromJSON(route["branch_id"]) != branch {
			return errors.New("Branch service writer route ownership mismatch")
		}
		uid := stringVal(nested(secret, "metadata", "uid"))
		if runtime != nil {
			var binding adapter.ManagedSQLBinding
			if uid == "" || (registryUID != "" && uid != registryUID) || stringVal(nested(secret, "metadata", "resourceVersion")) == "" ||
				nested(secret, "metadata", "deletionTimestamp") != nil ||
				dsgapi.UnmarshalObject(route["managed_binding"], &binding) != nil || binding.Validate() != nil ||
				binding.ProjectID != project || binding.BranchID != branch || binding.EndpointID != endpoint ||
				binding.Namespace != runtime.Plan.Namespace || binding.TenantID != runtime.Payload.TenantID ||
				binding.TimelineID != runtime.Payload.TimelineID || binding.VMUID != runtime.VMUID ||
				binding.Incarnation != runtime.Plan.Incarnation || binding.ComputeInstanceID != runtime.Plan.ComputeInstanceID ||
				binding.ConfigSecretUID != runtime.ConfigUID || binding.CredentialSecretUID != runtime.Plan.Credentials.UID ||
				binding.CredentialDataSHA256 != credentialDigest || binding.ServiceUID != serviceUID {
				return errDSGACreationIdentity
			}
			registryUID = uid
		} else if len(route["managed_binding"]) != 0 {
			return errDSGACreationIdentity
		}
		var roles map[string]json.RawMessage
		if err = json.Unmarshal(route["roles"], &roles); err != nil || roles == nil {
			return errors.New("writer route role registry unavailable")
		}
		previous, exists := roles[login]
		if enable {
			roles[login], _ = json.Marshal(verifier)
		} else {
			delete(roles, login)
		}
		route["roles"], _ = json.Marshal(roles)
		routes[key], _ = json.Marshal(route)
		if runtime != nil && enable && adapter.ValidateManagedSQLRoute(ctx, adapterKubernetes{kube}, runtime.Plan.Namespace, key, routes[key]) != nil {
			return errDSGACreationIdentity
		}
		if authorize != nil {
			if err := authorize(ctx, runtime); err != nil {
				return err
			}
		}
		if enable && bytes.Equal(previous, roles[login]) || !enable && !exists {
			return nil
		}
		b, err := json.Marshal(routes)
		if err != nil || len(b) > 2<<20 {
			return errDSGACreationIdentity
		}
		data, ok := secret["data"].(map[string]any)
		if !ok {
			return errDSGACreationIdentity
		}
		data["routes.json"] = base64.StdEncoding.EncodeToString(b)
		updated, err := kube.request(ctx, http.MethodPut, kube.path("secret", routesSecret), secret)
		var ke kubeError
		if errors.As(err, &ke) && ke.Status == 409 {
			continue
		}
		if err != nil || runtime == nil {
			return err
		}
		actual, err := secretText(updated, "routes.json")
		after, parseErr := managedSQLRouteMap([]byte(actual))
		if err != nil || parseErr != nil || stringVal(nested(updated, "metadata", "uid")) != uid ||
			stringVal(nested(updated, "metadata", "resourceVersion")) == "" || !bytes.Equal(after[key], routes[key]) {
			return errDSGACreationIdentity
		}
		return nil
	}
	return errors.New("Branch service credential registry conflict")
}

func stringValFromJSON(raw json.RawMessage) string {
	var value string
	_ = json.Unmarshal(raw, &value)
	return value
}

func dataAPIDeployment(p dataAPIPayload, namespace string, enable bool) (map[string]any, error) {
	hostnames, err := backendRuntimeHostnames("NEON_DATA_API_RUNTIME_HOSTNAMES")
	if err != nil {
		return nil, err
	}
	name := dataAPIName(p.BranchID)
	labels := dataAPILabels(p)
	labels["neon-control/data-api"] = p.BranchID
	authVolume := map[string]any{"name": "auth-config", "secret": map[string]any{"secretName": p.SecretRef, "defaultMode": int(0440), "items": []any{map[string]string{"key": "config.json", "path": "config.json"}, map[string]string{"key": "delegation-seed", "path": "delegation-seed"}}}}
	sqlVolume := map[string]any{"name": "sql-config", "secret": map[string]any{"secretName": p.SecretRef, "defaultMode": int(0440), "items": []any{map[string]string{"key": "postgrest.conf", "path": "postgrest.conf"}, map[string]string{"key": "delegation-jwks.json", "path": "delegation-jwks.json"}}}}
	security := map[string]any{"runAsNonRoot": true, "runAsUser": 65532, "runAsGroup": 65532, "fsGroup": 65532, "seccompProfile": map[string]any{"type": "RuntimeDefault"}}
	containerSecurity := map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": map[string]any{"drop": []string{"ALL"}}}
	mounts := func(name string) []any {
		return []any{map[string]any{"name": name, "mountPath": "/run/data-api", "readOnly": true}, map[string]any{"name": "tmp", "mountPath": "/tmp"}}
	}
	resources := map[string]any{"requests": map[string]string{"cpu": "50m", "memory": "48Mi"}, "limits": map[string]string{"cpu": "500m", "memory": "192Mi"}}
	const postgrestConfig = "/run/data-api/postgrest.conf"
	postgrest := record{"name": "postgrest", "image": env("NEON_DATA_API_POSTGREST_IMAGE", ""), "imagePullPolicy": "IfNotPresent",
		"args": []string{postgrestConfig}, "securityContext": containerSecurity, "resources": resources, "volumeMounts": mounts("sql-config"),
		"env": []record{{"name": "PGRST_ADMIN_SERVER_HOST", "value": "127.0.0.1"}, {"name": "PGRST_ADMIN_SERVER_PORT", "value": "3001"}},
		// The startup probe observes PostgREST's actual database pool and
		// schema cache. A recurring probe could keep an idle Writer awake.
		"startupProbe": record{"exec": record{"command": []string{"/opt/neon-control/postgrest", "--ready", postgrestConfig}},
			"timeoutSeconds": 3, "periodSeconds": 5, "failureThreshold": 36},
	}
	replicas := 1
	if !enable {
		replicas = 0
	}
	deployment := map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": name, "namespace": namespace, "labels": labels},
		"spec": map[string]any{"replicas": replicas, "strategy": map[string]any{"type": "Recreate"}, "selector": map[string]any{"matchLabels": map[string]string{"neon-control/data-api": p.BranchID}},
			"template": map[string]any{"metadata": map[string]any{"labels": labels, "annotations": map[string]string{"neon-control/generation": fmt.Sprint(p.Generation)}},
				"spec": map[string]any{"automountServiceAccountToken": false, "securityContext": security, "terminationGracePeriodSeconds": 15,
					"containers": []any{
						map[string]any{"name": "auth-entry", "image": env("NEON_DATA_API_GATEWAY_IMAGE", ""), "imagePullPolicy": "IfNotPresent", "securityContext": containerSecurity, "resources": resources, "volumeMounts": mounts("auth-config"),
							"ports":          []any{map[string]any{"name": "data", "containerPort": 9080}, map[string]any{"name": "health", "containerPort": 9081}},
							"env":            []any{map[string]string{"name": "NEON_DATA_API_CONFIG_FILE", "value": "/run/data-api/config.json"}, map[string]string{"name": "NEON_DATA_API_SIGNING_SEED_FILE", "value": "/run/data-api/delegation-seed"}, map[string]string{"name": "NEON_DATA_API_ALLOW_PLAINTEXT_UPSTREAM", "value": "true"}},
							"readinessProbe": map[string]any{"httpGet": map[string]any{"path": "/readyz", "port": "health"}, "periodSeconds": 5}, "livenessProbe": map[string]any{"httpGet": map[string]any{"path": "/healthz", "port": "health"}, "periodSeconds": 15}},
						postgrest,
					}, "volumes": []any{authVolume, sqlVolume, map[string]any{"name": "tmp", "emptyDir": map[string]any{"sizeLimit": "16Mi"}}}}}}}
	pod := nested(deployment, "spec", "template", "spec").(map[string]any)
	if _, err := addBranchRelayTLS(pod, name, namespace, "NEON_DATA_API_LAB_HTTP"); err != nil {
		return nil, err
	}
	if os.Getenv("NEON_DATA_API_VERIFY_WRITER_TLS") == "true" {
		secret := os.Getenv("NEON_DATA_API_WRITER_CA_SECRET")
		if secret == "" || os.Getenv("NEON_PG_TLS_MODE") != "verify-full" {
			return nil, errors.New("Data API Writer CA unavailable")
		}
		pod["volumes"] = append(pod["volumes"].([]any), record{"name": "writer-ca", "secret": record{"secretName": secret,
			"defaultMode": 0440, "items": []any{record{"key": "ca.crt", "path": "ca.crt"}}}})
		postgrest["volumeMounts"] = append(postgrest["volumeMounts"].([]any), record{"name": "writer-ca", "mountPath": "/run/data-api-writer-ca", "readOnly": true})
	}
	applyBackendRuntimeHostnames(pod, hostnames)
	return deployment, nil
}
func (s *server) reconcileDataAPIWorkload(ctx context.Context, p dataAPIPayload, enable bool) error {
	name := dataAPIName(p.BranchID)
	body, err := dataAPIDeployment(p, s.kube.namespace, enable)
	if err != nil {
		return err
	}
	service := map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"name": name, "labels": dataAPILabels(p)},
		"spec": map[string]any{"type": "ClusterIP", "selector": map[string]string{"neon-control/data-api": p.BranchID}, "ports": []any{map[string]any{"name": "data", "port": 9080, "targetPort": "data"}}}}
	if enable {
		if os.Getenv("NEON_DATA_API_VERIFY_WRITER_TLS") == "true" {
			if err := s.checkDataAPIWriterSecret(ctx, p); err != nil {
				return err
			}
		}
		original, err := s.kube.createOwned(ctx, "service", service, p.ProjectID, p.EndpointID)
		if err != nil {
			return err
		}
		if err := s.ensureBranchRelayCertificate(ctx, original, name, p.BranchID, p.ProjectID, p.EndpointID, "NEON_DATA_API_LAB_HTTP"); err != nil {
			return err
		}
	}
	current, err := s.kube.request(ctx, http.MethodGet, s.kube.path("deployment", name), nil)
	var ke kubeError
	if errors.As(err, &ke) && ke.Status == 404 && enable {
		_, err = s.kube.createOwned(ctx, "deployment", body, p.ProjectID, p.EndpointID)
	} else if err == nil {
		if !ownedDataAPI(current, p) {
			return errors.New("Data API workload ownership mismatch")
		}
		body["metadata"].(map[string]any)["resourceVersion"] = nested(current, "metadata", "resourceVersion")
		_, err = s.kube.request(ctx, http.MethodPut, s.kube.path("deployment", name), body)
	} else if errors.As(err, &ke) && ke.Status == 404 && !enable {
		return nil
	}
	if err != nil {
		return err
	}
	for {
		item, e := s.kube.request(ctx, http.MethodGet, s.kube.path("deployment", name), nil)
		if e != nil {
			return e
		}
		observed := number(nested(item, "status", "observedGeneration")) >= number(nested(item, "metadata", "generation"))
		if observed && ((!enable && number(nested(item, "status", "replicas")) == 0) || (enable && number(nested(item, "status", "availableReplicas")) == 1 && number(nested(item, "status", "updatedReplicas")) == 1)) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}
func (s *server) verifyDataAPILogin(ctx context.Context, p dataAPIPayload) error {
	secret, err := s.dataAPISecret(ctx, p)
	if err != nil {
		return err
	}
	password, err := secretText(secret, "password")
	if err != nil {
		return err
	}
	var conn *pgx.Conn
	for attempt := 0; attempt < 20; attempt++ {
		conn, err = connectSQL(ctx, s.proxyHost, s.proxyPort, dataAPILogin(p.BranchID), password, p.Spec.Database, selector(p.EndpointID))
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if _, err = conn.Exec(ctx, "SET ROLE "+pgQuote(dataAPIRole(p.BranchID))); err != nil {
		return sqlExecutionError{"query", err}
	}
	var valid bool
	err = conn.QueryRow(ctx, `SELECT NOT rolsuper AND NOT rolbypassrls FROM pg_roles WHERE rolname=current_user`).Scan(&valid)
	if err != nil {
		return sqlExecutionError{"query", err}
	}
	if !valid {
		return errors.New("Data API login privilege verification failed")
	}
	var grants bool
	err = conn.QueryRow(ctx, `SELECT has_schema_privilege(current_user,$1,'USAGE') AND NOT EXISTS (
		SELECT 1 FROM pg_class WHERE relnamespace=(SELECT oid FROM pg_namespace WHERE nspname=$1) AND relkind='r'
		AND NOT (has_table_privilege(current_user,oid,'SELECT') AND has_table_privilege(current_user,oid,'INSERT')
		AND has_table_privilege(current_user,oid,'UPDATE') AND has_table_privilege(current_user,oid,'DELETE')))`, p.Spec.Schema).Scan(&grants)
	if err != nil {
		return sqlExecutionError{"query", err}
	}
	if !grants {
		return errors.New("schema owner must grant application privileges to control_probe WITH GRANT OPTION")
	}
	return nil
}
