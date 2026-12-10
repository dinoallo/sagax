{{/*
Expand the name of the chart.
*/}}
{{- define "sagax-broker.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "sagax-broker.fullname" -}}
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
{{- define "sagax-broker.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels.
*/}}
{{- define "sagax-broker.labels" -}}
helm.sh/chart: {{ include "sagax-broker.chart" . }}
{{ include "sagax-broker.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service | quote }}
{{- end }}

{{/*
Selector labels.
*/}}
{{- define "sagax-broker.selectorLabels" -}}
app.kubernetes.io/name: {{ include "sagax-broker.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Name of the Secret holding the broker CA, server certificate and key.
*/}}
{{- define "sagax-broker.tlsSecretName" -}}
{{- if .Values.tls.existingSecret }}
{{- .Values.tls.existingSecret }}
{{- else }}
{{- printf "%s-tls" (include "sagax-broker.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{/*
Container and Service port name: "https" for mTLS, "http" in insecure mode.
*/}}
{{- define "sagax-broker.portName" -}}
{{- if .Values.insecure.enabled -}}
http
{{- else -}}
https
{{- end -}}
{{- end }}

{{/*
Scheme clients must use to reach the broker.
*/}}
{{- define "sagax-broker.scheme" -}}
{{- if .Values.insecure.enabled -}}
http
{{- else -}}
https
{{- end -}}
{{- end }}

{{/*
Name of the ServiceAccount used by the broker pods.
*/}}
{{- define "sagax-broker.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "sagax-broker.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Name of the Secret holding the OpenSSH user CA key.
*/}}
{{- define "sagax-broker.sshCASecretName" -}}
{{- if .Values.ssh.userCAKeySecret -}}
{{- .Values.ssh.userCAKeySecret -}}
{{- else -}}
{{- printf "%s-ssh-ca" (include "sagax-broker.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end }}

{{/*
Name of the ConfigMap holding the SSH policy.
*/}}
{{- define "sagax-broker.sshPolicyConfigMapName" -}}
{{- if .Values.ssh.policyConfigMap -}}
{{- .Values.ssh.policyConfigMap -}}
{{- else -}}
{{- printf "%s-ssh-policy" (include "sagax-broker.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end }}
