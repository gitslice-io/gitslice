{{- define "gitslice.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "gitslice.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "gitslice.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end -}}

{{- define "gitslice.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "gitslice.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "gitslice.apiPublicUrl" -}}
{{- if .Values.global.apiPublicUrl -}}
{{- .Values.global.apiPublicUrl | trimSuffix "/" -}}
{{- else -}}
{{- .Values.global.publicUrl | trimSuffix "/" -}}
{{- end -}}
{{- end -}}

{{- define "gitslice.serverEnv" -}}
- name: GITSLICE_DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ .Values.database.existingSecret | quote }}
      key: {{ .Values.database.urlKey | quote }}
{{- if .Values.database.clusterBusUrlKey }}
- name: GITSLICE_CLUSTER_BUS_DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ .Values.database.existingSecret | quote }}
      key: {{ .Values.database.clusterBusUrlKey | quote }}
{{- end }}
- name: OBJECT_STORE_TYPE
  value: {{ .Values.objectStore.type | quote }}
- name: GITSLICE_REQUIRE_DURABLE_STORE
  value: {{ ternary "1" "0" .Values.objectStore.requireDurable | quote }}
- name: S3_BUCKET
  value: {{ .Values.objectStore.bucket | quote }}
- name: S3_REGION
  value: {{ .Values.objectStore.region | quote }}
{{- if .Values.objectStore.endpoint }}
- name: S3_ENDPOINT
  value: {{ .Values.objectStore.endpoint | quote }}
{{- end }}
{{- if .Values.objectStore.prefix }}
- name: S3_PREFIX
  value: {{ .Values.objectStore.prefix | quote }}
{{- end }}
- name: S3_USE_PATH_STYLE
  value: {{ ternary "true" "false" .Values.objectStore.usePathStyle | quote }}
{{- if .Values.objectStore.existingSecret }}
- name: S3_ACCESS_KEY_ID
  valueFrom:
    secretKeyRef:
      name: {{ .Values.objectStore.existingSecret | quote }}
      key: {{ .Values.objectStore.accessKeyIdKey | quote }}
- name: S3_SECRET_ACCESS_KEY
  valueFrom:
    secretKeyRef:
      name: {{ .Values.objectStore.existingSecret | quote }}
      key: {{ .Values.objectStore.secretAccessKeyKey | quote }}
{{- end }}
- name: GITSLICE_SECRETS_KEY
  valueFrom:
    secretKeyRef:
      name: {{ .Values.secrets.existingSecret | quote }}
      key: {{ .Values.secrets.secretsKeyKey | quote }}
- name: GITSLICE_REQUIRE_SECRETS_KEY
  value: {{ ternary "1" "0" .Values.secrets.requireSecretsKey | quote }}
{{- end -}}
