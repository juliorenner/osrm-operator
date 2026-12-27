{{- define "type_members" -}}
{{- $field := . -}}
{{- if eq $field.Name "metadata" -}}
Refer to Kubernetes API documentation for fields of `metadata`.
{{- else -}}
{{ markdownRenderFieldDoc $field.Doc }}
{{- end -}}
{{- end -}}

{{- define "field_validation" -}}
{{- $field := . -}}
{{- range $field.Validation -}}
{{- if hasPrefix "Required" . -}}**Required** <br />
{{- else if hasPrefix "Optional" . -}}Optional <br />
{{- else if hasPrefix "XIntOrString" . -}}
{{- else if hasPrefix "Pattern: " . -}}
{{- /* An HTML code element with entities: a markdown code span would keep the
     table's \| escape and the default renderer's \{ \} escapes visible, and
     markdown would read brackets as links and drop backslashes. */ -}}
Pattern: <code>{{ trimPrefix "Pattern: " . | trimAll "`" | html | replace "|" "&#124;" | replace "*" "&#42;" | replace "_" "&#95;" | replace "[" "&#91;" | replace "]" "&#93;" | replace "\\" "&#92;" }}</code> <br />
{{- else -}}{{ markdownRenderFieldDoc . }} <br />
{{- end -}}
{{- end -}}
{{- with index $field.Markers "kubebuilder:validation:XValidation" -}}
{{- range . -}}Rule: {{ markdownRenderFieldDoc .Message }} <br />
{{- end -}}
{{- end -}}
{{- end -}}
