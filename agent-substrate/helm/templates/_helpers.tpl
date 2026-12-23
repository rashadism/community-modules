{{- define "runtime.labels" -}}
app.kubernetes.io/part-of: openriti-substrate-runtime
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version | replace "+" "_" }}
{{- with .Values.global.commonLabels }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{- define "runtime.substrate.api" -}}
{{- .Values.substrate.api | default (printf "api.%s.svc:443" .Values.substrate.namespace) -}}
{{- end -}}

{{- define "runtime.substrate.router" -}}
{{- .Values.substrate.router | default (printf "https://atenet-router.%s.svc:443" .Values.substrate.namespace) -}}
{{- end -}}

{{- define "runtime.substrate.issuer" -}}
{{- .Values.substrate.actorTokenIssuer | default (printf "https://idp.%s.svc" .Values.substrate.namespace) -}}
{{- end -}}

{{- define "runtime.api.host" -}}
{{- printf "runtime-api.%s.svc.%s" .Release.Namespace .Values.kubernetesClusterDomain -}}
{{- end -}}

{{/* The identity a ServiceAccount of this chart signs in to Agent Substrate with. */}}
{{- define "runtime.principal" -}}
{{- printf "spiffe://%s/ns/%s/sa/%s" .root.Values.substrate.trustDomain .root.Release.Namespace .name -}}
{{- end -}}

{{/* A client certificate and the CA that verifies Agent Substrate's servers. */}}
{{- define "runtime.substrate.volume" -}}
- name: substrate
  projected:
    sources:
    - podCertificate:
        signerName: {{ .Values.substrate.signers.podIdentity }}
        keyType: ECDSAP256
        credentialBundlePath: credential-bundle.pem
    - clusterTrustBundle:
        signerName: {{ .Values.substrate.signers.serviceDNS }}
        labelSelector:
          matchLabels:
            podcert.ate.dev/canarying: live
        path: ca.crt
{{- end -}}

{{- define "runtime.substrate.args" -}}
- --substrate-ca-file=/var/run/substrate/ca.crt
- --substrate-client-cert-file=/var/run/substrate/credential-bundle.pem
{{- end -}}

{{/* Flags runtime-api and runtime-proxy share. */}}
{{- define "runtime.caller.args" -}}
- --substrate-router={{ include "runtime.substrate.router" . }}
- --actor-token-issuer={{ include "runtime.substrate.issuer" . }}
- --cluster-domain={{ .Values.kubernetesClusterDomain }}
- --replica-id=$(POD_NAME)
- {{ printf "--component-audience=%s" .Values.componentToken.audience | quote }}
- {{ printf "--call-audience=%s/call" .Values.componentToken.audience | quote }}
{{- end -}}

{{- define "runtime.env" -}}
- name: POD_NAME
  valueFrom:
    fieldRef:
      fieldPath: metadata.name
- name: RUNTIME_POSTGRES_DSN
  valueFrom:
    secretKeyRef:
      name: {{ .Values.postgres.connectionStringSecretRef.name }}
      key: {{ .Values.postgres.connectionStringSecretRef.key }}
{{- end -}}

{{/* By digest when one is set, by tag otherwise. */}}
{{- define "runtime.image" -}}
{{- if .Values.image.digest -}}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest -}}
{{- else -}}
{{- printf "%s:%s" .Values.image.repository (.Values.image.tag | default .Chart.AppVersion) -}}
{{- end -}}
{{- end -}}

{{- define "runtime.probes" -}}
livenessProbe:
  httpGet:
    path: /healthz
    port: health
  initialDelaySeconds: 5
readinessProbe:
  httpGet:
    path: /readyz
    port: health
{{- end -}}

{{- define "runtime.containerSecurityContext" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop: [ALL]
{{- end -}}

{{- define "runtime.podSecurityContext" -}}
runAsNonRoot: true
runAsUser: 10500
runAsGroup: 10500
seccompProfile:
  type: RuntimeDefault
{{- end -}}

{{/* A ServiceAccount, and the pod and token lookups that identify a caller. */}}
{{- define "runtime.caller.rbac" -}}
apiVersion: v1
kind: ServiceAccount
metadata:
  name: {{ .name }}
  namespace: {{ .root.Release.Namespace }}
  labels:
    {{- include "runtime.labels" .root | nindent 4 }}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: {{ .name }}-{{ .root.Release.Namespace }}
  labels:
    {{- include "runtime.labels" .root | nindent 4 }}
rules:
- apiGroups: [""]
  resources: ["pods"]
  verbs: ["get", "list", "watch"]
- apiGroups: ["authentication.k8s.io"]
  resources: ["tokenreviews"]
  verbs: ["create"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: {{ .name }}-{{ .root.Release.Namespace }}
  labels:
    {{- include "runtime.labels" .root | nindent 4 }}
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: {{ .name }}-{{ .root.Release.Namespace }}
subjects:
- kind: ServiceAccount
  name: {{ .name }}
  namespace: {{ .root.Release.Namespace }}
{{- end -}}
