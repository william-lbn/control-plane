{{/* These references must never alias a Secret already used by another component. */}}
{{- define "neonControl.checkSQLWakeSecretRefs" -}}
{{- range $field, $value := .settings -}}
{{- if kindIs "map" $value -}}
{{- include "neonControl.checkSQLWakeSecretRefs" (dict "settings" $value "reserved" $.reserved) -}}
{{- else if and (hasSuffix "Secret" $field) (kindIs "string" $value) (has $value $.reserved) -}}
{{- fail "sqlWake requires dedicated TLS and ticket Secrets, separate from existing Secret references" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "neonControl.validateSQLWake" -}}
{{- $wake := .Values.sqlWake -}}
{{- if not (and .Values.worker.enabled .Values.api.creationEnabled .Values.dsga.createEnabled .Values.dsga.runtimeCatalogSecret .Values.dsga.suspensionEnabled .Values.dsga.autoSuspensionEnabled) -}}
{{- fail "sqlWake requires a separate Worker, API creation and a DSGA catalog with creation, suspension and automatic suspension enabled" -}}
{{- end -}}
{{- if or (not (kindIs "string" $wake.serviceName)) (not (regexMatch "^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$" $wake.serviceName)) (regexMatch "^cp-[a-f0-9]{16}(-management)?$" $wake.serviceName) (eq $wake.serviceName "neon-auth-mailbox") -}}
{{- fail "sqlWake.serviceName must identify a distinct internal Service" -}}
{{- end -}}
{{- $name := include "neonControl.name" . -}}
{{- if or (not (kindIs "string" $wake.adapterServiceAccount)) (not (regexMatch "^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$" $wake.adapterServiceAccount)) (has $wake.adapterServiceAccount (list "default" (printf "%s-api" $name) (printf "%s-worker" $name))) -}}
{{- fail "sqlWake.adapterServiceAccount must identify the distinct Adapter workload in this namespace" -}}
{{- end -}}
{{- range $suffix := list "api" "web" "s3" "ai" "functions-artifact" "functions-http" "function-edge-broker" "s3-https" "minio-console-https" -}}
{{- if eq $wake.serviceName (printf "%s-%s" $name $suffix) -}}
{{- fail "sqlWake.serviceName conflicts with another control-plane Service" -}}
{{- end -}}
{{- end -}}
{{- if or (not (regexMatch "^[1-9][0-9]{0,4}$" (toJson $wake.brokerPort))) (gt (int $wake.brokerPort) 65535) -}}
{{- fail "sqlWake.brokerPort must be an integer from 1 to 65535" -}}
{{- end -}}
{{/* Check the existing API process listeners, never choose the site's broker port. */}}
{{- $port := int $wake.brokerPort -}}
{{- $edge := dig "edge" "enabled" false .Values.functions -}}
{{- $s3 := and .Values.objectStorage.enabled .Values.objectStorage.s3.apiListenerEnabled (or .Values.objectStorage.s3.enabled .Values.objectStorage.internalTLS) -}}
{{- if or (eq $port 8788) (and $s3 (eq $port 8793)) (and .Values.functions.enabled $edge (eq $port 8795)) (and .Values.functions.enabled .Values.functions.publicHTTP.enabled (not $edge) (eq $port 8792)) -}}
{{- fail "sqlWake.brokerPort conflicts with an existing API listener" -}}
{{- end -}}
{{- if or (not (regexMatch "^[1-9][0-9]{0,2}$" (toJson $wake.connectTimeoutSeconds))) (lt (int $wake.connectTimeoutSeconds) 5) (gt (int $wake.connectTimeoutSeconds) 150) -}}
{{- fail "sqlWake.connectTimeoutSeconds must be an integer from 5 to 150" -}}
{{- end -}}
{{- $dns := "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?([.][a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)*$" -}}
{{- if or (not (kindIs "string" $wake.adapterName)) (gt (len $wake.adapterName) 253) (not (contains "." $wake.adapterName)) (not (regexMatch $dns $wake.adapterName)) (regexMatch "^[0-9]+([.][0-9]+){3}$" $wake.adapterName) -}}
{{- fail "sqlWake.adapterName must match the single DNS SAN in the Adapter client certificate" -}}
{{- end -}}
{{- $reserved := list -}}
{{- range $field := list "brokerTLSSecret" "ticketKeySecret" -}}
{{- $secret := get $wake $field -}}
{{- if or (not (kindIs "string" $secret)) (gt (len $secret) 253) (not (regexMatch $dns $secret)) (has $secret $reserved) (regexMatch "^cp-[a-f0-9]{16}-(config|credentials)$" $secret) (eq $secret "neon-control-routes") -}}
{{- fail (printf "sqlWake.%s must identify a separate existing Secret" $field) -}}
{{- end -}}
{{- $reserved = append $reserved $secret -}}
{{- end -}}
{{- include "neonControl.checkSQLWakeSecretRefs" (dict "settings" (omit .Values "sqlWake") "reserved" $reserved) -}}
{{- range .Values.imagePullSecrets -}}
{{- if and (kindIs "map" .) (has .name $reserved) -}}
{{- fail "sqlWake cannot reuse an image pull Secret" -}}
{{- end -}}
{{- end -}}
{{- end -}}
