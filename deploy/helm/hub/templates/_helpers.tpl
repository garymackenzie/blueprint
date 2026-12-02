{{- define "hub.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "hub.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "hub.labels" -}}
{{ include "hub.selectorLabels" . }}
app.kubernetes.io/version: {{ .Values.image.tag | default .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: blueprint
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end -}}

{{- define "hub.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- .Values.serviceAccount.name | default (include "hub.fullname" .) -}}
{{- else -}}
{{- .Values.serviceAccount.name | default "default" -}}
{{- end -}}
{{- end -}}

{{- define "hub.databaseSecretName" -}}
{{- if .Values.database.existingSecret -}}
{{- .Values.database.existingSecret -}}
{{- else -}}
{{- printf "%s-database" (include "hub.fullname" .) -}}
{{- end -}}
{{- end -}}

{{/* NATS is used: agent tunnels are on and nats.url is set. */}}
{{- define "hub.natsOn" -}}
{{- if and (ne .Values.ca.mode "off") .Values.nats.url -}}true{{- end -}}
{{- end -}}

{{/* The hub signs in to NATS with a creds file or nkey from a Secret. */}}
{{- define "hub.natsAuth" -}}
{{- if and (include "hub.natsOn" .) .Values.nats.auth.existingSecret -}}true{{- end -}}
{{- end -}}

{{/* The hub verifies NATS with a CA, or presents a client certificate, from a Secret. */}}
{{- define "hub.natsTLS" -}}
{{- if and (include "hub.natsOn" .) .Values.nats.tls.existingSecret -}}true{{- end -}}
{{- end -}}
