{{/*
Expand the name of the chart.
*/}}
{{- define "sagax-agent.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "sagax-agent.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Chart label value.
*/}}
{{- define "sagax-agent.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels.
*/}}
{{- define "sagax-agent.labels" -}}
helm.sh/chart: {{ include "sagax-agent.chart" . }}
{{ include "sagax-agent.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service | quote }}
{{- end }}

{{/*
Selector labels.
*/}}
{{- define "sagax-agent.selectorLabels" -}}
app.kubernetes.io/name: {{ include "sagax-agent.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Name of the ServiceAccount used by the agent pod.
*/}}
{{- define "sagax-agent.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "sagax-agent.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Whether the agent pod should mount a service account token. tokenrequest mode
requires it; file mode defaults to no token because the agent does not call the
Kubernetes API.
*/}}
{{- define "sagax-agent.automountServiceAccountToken" -}}
{{- if eq .Values.credentials.mode "tokenrequest" -}}
{{- .Values.serviceAccount.automount -}}
{{- else -}}
{{- .Values.serviceAccount.automountFileMode -}}
{{- end -}}
{{- end }}

{{/*
Name of the ServiceAccount whose cluster-admin token is minted in
tokenrequest mode.
*/}}
{{- define "sagax-agent.credentialServiceAccountName" -}}
{{- default (printf "%s-credential" (include "sagax-agent.fullname" .) | trunc 63 | trimSuffix "-") .Values.credentials.tokenServiceAccount }}
{{- end }}

{{/*
Namespace of the credential ServiceAccount. Defaults to the release namespace.
*/}}
{{- define "sagax-agent.tokenNamespace" -}}
{{- default .Release.Namespace .Values.credentials.tokenNamespace }}
{{- end }}

{{/*
Name of the ClusterRoleBinding that binds the credential ServiceAccount.
*/}}
{{- define "sagax-agent.credentialBindingName" -}}
{{- printf "%s-credential" (include "sagax-agent.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Name of the Role/RoleBinding that lets the agent mint tokens.
*/}}
{{- define "sagax-agent.tokenRequestRoleName" -}}
{{- printf "%s-tokenrequest" (include "sagax-agent.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Name of the Secret holding the broker CA and the agent client certificate.
*/}}
{{- define "sagax-agent.tlsSecretName" -}}
{{- if .Values.tls.existingSecret }}
{{- .Values.tls.existingSecret }}
{{- else }}
{{- printf "%s-tls" (include "sagax-agent.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{/*
Name of the Secret holding the pre-provisioned admin kubeconfig (file mode).
*/}}
{{- define "sagax-agent.kubeconfigSecretName" -}}
{{- default (printf "%s-kubeconfig" (include "sagax-agent.fullname" .) | trunc 63 | trimSuffix "-") .Values.credentials.kubeconfigExistingSecret }}
{{- end }}

{{/*
Validate the values that the templates depend on. Called from deployment.yaml.
*/}}
{{- define "sagax-agent.validate" -}}
{{- $mode := .Values.credentials.mode -}}
{{- if not (has $mode (list "file" "tokenrequest")) -}}
{{- fail (printf "credentials.mode must be \"file\" or \"tokenrequest\", got %q" $mode) -}}
{{- end -}}
{{- if not .Values.broker.url -}}
{{- fail "broker.url is required (for example https://192.168.128.103:8443)" -}}
{{- end -}}
{{- if .Values.broker.insecure -}}
{{- if not (regexMatch "^https?://" .Values.broker.url) -}}
{{- fail "broker.url must start with http:// or https://" -}}
{{- end -}}
{{- else -}}
{{- if not (regexMatch "^https://" .Values.broker.url) -}}
{{- fail "broker.url must start with https:// because the broker only speaks mTLS; set broker.insecure=true for a plaintext testing setup" -}}
{{- end -}}
{{- if not .Values.tls.existingSecret -}}
{{- $ca := required "tls.ca is required when tls.existingSecret is not set" .Values.tls.ca -}}
{{- $cert := required "tls.cert is required when tls.existingSecret is not set" .Values.tls.cert -}}
{{- $key := required "tls.key is required when tls.existingSecret is not set" .Values.tls.key -}}
{{- end -}}
{{- end -}}
{{- if not .Values.cluster.name -}}
{{- fail "cluster.name is required" -}}
{{- end -}}
{{- if not .Values.cluster.uid -}}
{{- fail "cluster.uid is required" -}}
{{- end -}}
{{- if and (eq $mode "tokenrequest") (not .Values.cluster.apiServer) -}}
{{- fail "cluster.apiServer is required in tokenrequest mode" -}}
{{- end -}}
{{- if and .Values.cluster.apiServer (not (regexMatch "^https://" .Values.cluster.apiServer)) -}}
{{- fail "cluster.apiServer must start with https://" -}}
{{- end -}}
{{- if and .Values.cluster.apiServer (contains "kubernetes.default.svc" .Values.cluster.apiServer) -}}
{{- fail "cluster.apiServer must be reachable from outside the cluster, not kubernetes.default.svc" -}}
{{- end -}}
{{- if eq $mode "file" -}}
{{- if and (not .Values.credentials.kubeconfig) (not .Values.credentials.kubeconfigExistingSecret) -}}
{{- fail "credentials.kubeconfig or credentials.kubeconfigExistingSecret is required in file mode" -}}
{{- end -}}
{{- if and .Values.credentials.kubeconfig .Values.credentials.kubeconfigExistingSecret -}}
{{- fail "credentials.kubeconfig and credentials.kubeconfigExistingSecret are mutually exclusive; set only one" -}}
{{- end -}}
{{- if and (not .Values.cluster.apiServer) .Values.credentials.kubeconfig (contains "kubernetes.default.svc" .Values.credentials.kubeconfig) -}}
{{- fail "credentials.kubeconfig uses kubernetes.default.svc and cluster.apiServer is empty; set cluster.apiServer to an externally reachable https address" -}}
{{- end -}}
{{- end -}}
{{- if and (eq $mode "tokenrequest") (not .Values.serviceAccount.automount) -}}
{{- fail "serviceAccount.automount must be true in tokenrequest mode" -}}
{{- end -}}
{{- end -}}
