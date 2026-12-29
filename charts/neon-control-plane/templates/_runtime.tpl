{{- define "neonControl.runtimeEnv" -}}
{{- if and (ne .Values.clusterDomain "cluster.local") (or .Values.managedAuth.enabled .Values.dataAPI.enabled) }}
- {name: NEON_CLUSTER_DOMAIN, value: {{ .Values.clusterDomain | quote }}}
{{- end }}
{{- if .Values.sqlWake.enabled }}
- {name: NEON_DSGA_ADAPTER_SERVICE_ACCOUNT, value: {{ .Values.sqlWake.adapterServiceAccount | quote }}}
{{- end }}
{{- with .Values.objectStorage.internalTLS }}
{{- $gateway := default (printf "%s-s3" (include "neonControl.name" $)) $.Values.objectStorage.s3.gatewayService }}
{{- if or (not (hasPrefix (printf "minio.%s.svc." $.Release.Namespace) .minioDNS)) (not (or (eq .s3DNS $gateway) (hasPrefix (printf "%s.%s.svc." $gateway $.Release.Namespace) .s3DNS))) (eq .caSecret .s3ServerSecret) }}
{{- fail "Object trust requires the original MinIO and S3 Service DNS and separate public CA and server Secrets" }}
{{- end }}
{{- end }}
{{- if or (and .Values.managedAuth.enabled (not .Values.managedAuth.labHTTP)) (and .Values.dataAPI.enabled (not .Values.dataAPI.labHTTP)) }}
{{- if not (and .Values.branchRelayClientSecret .Values.api.cookieSecure) }}
{{- fail "Branch relay TLS requires branchRelayClientSecret and api.cookieSecure" }}
{{- end }}
- {name: NEON_BRANCH_RELAY_CLIENT_DNS, value: {{ printf "%s-api.%s.svc.%s" (include "neonControl.name" .) .Release.Namespace .Values.clusterDomain | quote }}}
{{- end }}
{{- if .Values.realtime.enabled }}
{{- if not (and .Values.backendCredentials.enabled .Values.worker.enabled) }}
{{- fail "Realtime requires Backend credentials and a separated Worker" }}
{{- end }}
- {name: NEON_REALTIME_ENABLED, value: 'true'}
- {name: NEON_REALTIME_SUBSCRIPTION_LIMIT, value: {{ .Values.realtime.subscriptionLimit | quote }}}
- {name: NEON_REALTIME_SOURCE_LIMIT, value: {{ .Values.realtime.sourceLimit | quote }}}
- {name: NEON_REALTIME_CREDENTIAL_NAMESPACE, value: {{ include "neonControl.realtimeCredentialNamespace" . | quote }}}
{{- end }}
{{- if and .Values.functions.managerCertificateRenewal.enabled (not .Values.functions.enabled) }}
{{- fail "Manager certificate renewal requires functions.enabled" }}
{{- end }}
{{- if and .Values.functions.branchCopies.enabled (not .Values.functions.enabled) }}
{{- fail "Function branch copies require functions.enabled" }}
{{- end }}
{{- if and .Values.functions.outputLogs.enabled (not .Values.functions.enabled) }}
{{- fail "Function output collection requires functions.enabled" }}
{{- end }}
{{- if and .Values.functions.schedules.enabled (not .Values.functions.enabled) }}
{{- fail "Functions schedules require functions.enabled" }}
{{- end }}
{{- $privateObjects := default false .Values.functions.objectEvents.privateOnly }}
{{- if and $privateObjects (or (not .Values.functions.enabled) (not .Values.objectStorage.enabled) (not .Values.worker.enabled) .Values.functions.publicHTTP.enabled .Values.functions.publicHTTP.origin .Values.functions.schedules.enabled .Values.functions.edge.enabled) }}
{{- fail "Private object triggers require Functions, Object Storage and a separate Worker without public HTTP, public origin, edge or schedules" }}
{{- end }}
{{- if and .Values.functions.objectEvents.enabled (or (not .Values.functions.enabled) (not (or $privateObjects .Values.functions.publicHTTP.enabled)) (not .Values.objectStorage.enabled)) }}
{{- fail "Functions object events require Functions, Object Storage and an explicit public or private delivery mode" }}
{{- end }}
{{- if and .Values.objectStorage.s3.enabled (not .Values.objectStorage.enabled) }}
{{- fail "S3 requires objectStorage.enabled" }}
{{- end }}
{{- if .Values.functions.enabled }}
{{- if and .Values.functions.schedules.enabled (not .Values.functions.publicHTTP.enabled) }}
{{- fail "Functions schedules require functions.publicHTTP.enabled" }}
{{- end }}
- {name: NEON_FUNCTION_SCHEDULES_ENABLED, value: {{ .Values.functions.schedules.enabled | quote }}}
- {name: NEON_FUNCTION_OBJECT_EVENTS_ENABLED, value: {{ .Values.functions.objectEvents.enabled | quote }}}
{{- if $privateObjects }}
- {name: NEON_FUNCTION_OBJECT_EVENTS_PRIVATE_ONLY, value: 'true'}
{{- end }}
- {name: NEON_FUNCTION_OUTPUT_ENABLED, value: {{ .Values.functions.outputLogs.enabled | quote }}}
- {name: NEON_FUNCTION_BRANCH_COPY_ENABLED, value: {{ .Values.functions.branchCopies.enabled | quote }}}
- {name: NEON_FUNCTION_MANAGER_RENEWAL_ENABLED, value: {{ .Values.functions.managerCertificateRenewal.enabled | quote }}}
- {name: NEON_FUNCTION_MANAGER_RENEW_BEFORE_SECONDS, value: {{ .Values.functions.managerCertificateRenewal.renewBeforeSeconds | quote }}}
- {name: NEON_FUNCTIONS_PREVIEW_ENABLED, value: 'true'}
- {name: NEON_FUNCTIONS_CONFIG_FILE, value: /run/functions-common/config.json}
{{- if .Values.functions.publicHTTP.enabled }}
{{- if not (regexMatch "^https?://[a-zA-Z0-9.-]+(:[0-9]{1,5})?$" .Values.functions.publicHTTP.origin) }}
{{- fail "Functions origin must be a path-free HTTP(S) IPv4/DNS authority" }}
{{- end }}
{{- $functionHost := lower (regexReplaceAll "^https?://([^/:]+)(:[0-9]+)?$" .Values.functions.publicHTTP.origin "${1}") }}
{{- $consoleOrigin := required "Functions requires managedAuth.publicOrigin as the Console origin reference, including when Auth is disabled" .Values.managedAuth.publicOrigin }}
{{- $consoleHost := lower (regexReplaceAll "^https?://([^/:]+)(:[0-9]+)?$" $consoleOrigin "${1}") }}
{{- if and $consoleHost (eq $functionHost $consoleHost) }}
{{- fail "Functions requires a separate hostname/IP; ports alone do not isolate browser cookies" }}
{{- end }}
{{- if eq .Values.functions.publicHTTP.origin .Values.managedAuth.publicOrigin }}
{{- fail "Functions HTTP must use a separate origin from Console/Auth" }}
{{- end }}
{{- if and (hasPrefix "http://" .Values.functions.publicHTTP.origin) (not .Values.functions.publicHTTP.labHTTP) }}
{{- fail "Functions cleartext requires explicit functions.publicHTTP.labHTTP" }}
{{- end }}
- {name: NEON_FUNCTIONS_PUBLIC_ORIGIN, value: {{ required "Functions publicHTTP.origin is required" .Values.functions.publicHTTP.origin | quote }}}
- {name: NEON_FUNCTIONS_PUBLIC_BIND, value: ':8792'}
- {name: NEON_FUNCTIONS_PUBLIC_LAB_HTTP, value: {{ .Values.functions.publicHTTP.labHTTP | quote }}}
{{- end }}
{{- end }}
{{- if .Values.objectStorage.enabled }}
{{- if .Values.objectStorage.internalTLS }}
- {name: NEON_OBJECT_STORAGE_CA_FILE, value: /run/object-trust/ca.crt}
- {name: NEON_OBJECT_STORAGE_SERVER_DNS, value: {{ .Values.objectStorage.internalTLS.minioDNS | quote }}}
{{- end }}
- {name: NEON_OBJECT_STORAGE_CONFIG_FILE, value: /run/product-storage/config.json}
{{- if .Values.objectStorage.s3.enabled }}
{{- if not (regexMatch "^https?://[a-zA-Z0-9.-]+(:[0-9]{1,5})?$" .Values.objectStorage.s3.origin) }}
{{- fail "S3 origin must be a path-free HTTP(S) IPv4/DNS authority" }}
{{- end }}
{{- if not .Values.backendCredentials.enabled }}
{{- fail "S3 requires backendCredentials.enabled" }}
{{- end }}
{{- if and (hasPrefix "http://" .Values.objectStorage.s3.origin) (not .Values.objectStorage.s3.labHTTP) }}
{{- fail "S3 cleartext requires explicit objectStorage.s3.labHTTP" }}
{{- end }}
- {name: NEON_S3_PUBLIC_ORIGIN, value: {{ required "S3 origin required" .Values.objectStorage.s3.origin | quote }}}
- {name: NEON_S3_REGION, value: {{ .Values.objectStorage.s3.region | quote }}}
- {name: NEON_S3_LAB_HTTP, value: {{ .Values.objectStorage.s3.labHTTP | quote }}}
- {name: NEON_S3_BIND, value: ':8793'}
{{- end }}
{{- end }}
{{- if .Values.managedAuth.enabled }}
{{- if .Values.managedAuth.integrationsSecret }}
- {name: NEON_AUTH_INTEGRATIONS_SECRET, value: {{ .Values.managedAuth.integrationsSecret | quote }}}
{{- end }}
{{- if .Values.managedAuth.mail.enabled }}
- {name: NEON_AUTH_MAIL_ENABLED, value: 'true'}
- {name: NEON_AUTH_MAIL_SECRET, value: {{ required "Auth mail requires managedAuth.mail.existingSecret" .Values.managedAuth.mail.existingSecret | quote }}}
{{- end }}
{{- if or (not .Values.managedAuth.publicOrigin) (and (not .Values.managedAuth.labHTTP) (not (hasPrefix "https://" .Values.managedAuth.publicOrigin))) }}
{{- fail "Managed Auth requires a public origin; branch relay TLS requires an HTTPS origin" }}
{{- end }}
{{- if or (not .Values.managedAuth.pgCASecret) (not .Values.managedAuth.pgServerName) }}
{{- fail "Managed Auth requires an explicit SQL CA Secret and certificate DNS identity" }}
{{- end }}
- {name: NEON_AUTH_ENABLED, value: 'true'}
- {name: NEON_AUTH_LAB_HTTP, value: {{ .Values.managedAuth.labHTTP | quote }}}
- {name: NEON_AUTH_RUNTIME_IMAGE, value: {{ .Values.managedAuth.runtimeImage | quote }}}
{{- with .Values.managedAuth.runtimeHostnames }}
- {name: NEON_AUTH_RUNTIME_HOSTNAMES, value: {{ join "," . | quote }}}
{{- end }}
- {name: NEON_AUTH_PUBLIC_ORIGIN, value: {{ .Values.managedAuth.publicOrigin | quote }}}
- {name: NEON_AUTH_PG_CA_SECRET, value: {{ .Values.managedAuth.pgCASecret | quote }}}
- {name: NEON_AUTH_PG_CA_KEY, value: {{ .Values.managedAuth.pgCAKey | quote }}}
- {name: NEON_AUTH_PG_SERVER_NAME, value: {{ .Values.managedAuth.pgServerName | quote }}}
{{- end }}
{{- if and .Values.api.pitrEnabled (not .Values.api.creationEnabled) }}
{{- fail "Historical branch restore requires api.creationEnabled" }}
{{- end }}
{{- if .Values.dataAPI.enabled }}
{{- if and (not .Values.dataAPI.labHTTP) (not .Values.dataAPI.verifyWriterTLS) }}
{{- fail "Data API branch relay TLS requires dataAPI.verifyWriterTLS" }}
{{- end }}
- {name: NEON_DATA_API_ENABLED, value: 'true'}
{{- if .Values.dataAPI.verifyWriterTLS }}
{{- if ne .Values.api.pgTLSMode "verify-full" }}
{{- fail "Data API Writer verification requires api.pgTLSMode=verify-full" }}
{{- end }}
- {name: NEON_DATA_API_VERIFY_WRITER_TLS, value: 'true'}
- {name: NEON_DATA_API_WRITER_CA_SECRET, value: {{ required "Data API Writer verification requires api.pgCASecret" .Values.api.pgCASecret | quote }}}
{{- end }}
- {name: NEON_DATA_API_LAB_HTTP, value: {{ .Values.dataAPI.labHTTP | quote }}}
- {name: NEON_DATA_API_GATEWAY_IMAGE, value: {{ .Values.dataAPI.gatewayImage | quote }}}
- {name: NEON_DATA_API_POSTGREST_IMAGE, value: {{ .Values.dataAPI.postgrestImage | quote }}}
{{- with .Values.dataAPI.runtimeHostnames }}
- {name: NEON_DATA_API_RUNTIME_HOSTNAMES, value: {{ join "," . | quote }}}
{{- end }}
{{- end }}
- {name: NEON_KUBE_NAMESPACE, value: {{ .Release.Namespace | quote }}}
- {name: NEON_V2_CREATE_ENABLED, value: {{ .Values.api.creationEnabled | quote }}}
- {name: NEON_V2_PITR_ENABLED, value: {{ .Values.api.pitrEnabled | quote }}}
- {name: NEON_V2_SCALE_ZERO_ENABLED, value: {{ .Values.api.scaleToZeroEnabled | quote }}}
{{- if and .Values.dsga.autoSuspensionEnabled (not .Values.dsga.suspensionEnabled) }}
{{- fail "dsga.autoSuspensionEnabled requires dsga.suspensionEnabled" }}
{{- end }}
- {name: NEON_DSGA_AUTO_SUSPENSION_ENABLED, value: {{ .Values.dsga.autoSuspensionEnabled | quote }}}
- {name: NEON_COOKIE_SECURE, value: {{ .Values.api.cookieSecure | quote }}}
- {name: NEON_PROXY_HOST, value: {{ .Values.api.proxyHost | quote }}}
- {name: NEON_PROXY_PORT, value: {{ .Values.api.proxyPort | quote }}}
- {name: NEON_PUBLIC_PROXY_HOST, value: {{ .Values.api.publicProxyHost | quote }}}
- {name: NEON_PUBLIC_PROXY_PORT, value: {{ .Values.api.publicProxyPort | quote }}}
- {name: NEON_PG_TLS_MODE, value: {{ .Values.api.pgTLSMode | quote }}}
- {name: NEON_VM_COMPUTE_IMAGE, value: {{ .Values.api.computeImage | quote }}}
- {name: NEON_COMPUTE_GATEWAY_URL, value: {{ .Values.api.computeGatewayURL | quote }}}
- {name: NEON_COMPUTE_CONTROL_HOST, value: {{ .Values.api.computeControlHost | quote }}}
- {name: NEON_V2_IDEMPOTENCY_KEY_FILE, value: /run/neon-secrets/idempotency-key}
- name: NEON_V2_DATABASE_URL
  valueFrom: {secretKeyRef: {name: {{ .Values.api.existingSecret }}, key: database-url}}
{{- if .Values.api.pgCASecret }}
- {name: NEON_PG_CA_FILE, value: /run/pg-ca/ca.crt}
{{- end }}
{{- end -}}
