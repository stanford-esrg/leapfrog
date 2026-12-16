package modules

import (
	"mime"

	"leapfrog/modules/jsengine"
)

// fetchedScriptText is a fetched script's body as the UTF-8 text the JS engine
// runs, decoded from the charset its Content-Type names (see
// jsengine.SourceText). The archive keeps the bytes as they came.
func fetchedScriptText(meta PageMetadata) string {
	return jsengine.SourceText(string(meta.Body), contentTypeCharset(meta.ContentType))
}

// contentTypeCharset is a Content-Type's charset parameter, or "".
func contentTypeCharset(contentType string) string {
	if _, params, err := mime.ParseMediaType(contentType); err == nil {
		return params["charset"]
	}
	return ""
}
