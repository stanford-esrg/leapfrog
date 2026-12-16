package warc

import (
	"io"
)

func (c *CustomHTTPClient) WriteRecord(WARCTargetURI, WARCType, contentType, payloadString string, payloadReader io.Reader) {
	c.WriteRecordWithHeaders(WARCTargetURI, WARCType, contentType, nil, payloadString, payloadReader)
}

// WriteRecordWithHeaders is a Leapfrog fork addition: like WriteRecord, but
// lets the caller set arbitrary extra WARC headers, e.g. WARC-Profile and
// WARC-Refers-To-* for a hand-written "revisit" record.
func (c *CustomHTTPClient) WriteRecordWithHeaders(WARCTargetURI, WARCType, contentType string, extraHeaders map[string]string, payloadString string, payloadReader io.Reader) {
	// Initialize the record
	metadataRecord := NewRecord("", false)

	// Set the headers
	metadataRecord.Header.Set("WARC-Type", WARCType)
	metadataRecord.Header.Set("WARC-Target-URI", WARCTargetURI)

	if contentType != "" {
		metadataRecord.Header.Set("Content-Type", contentType)
	}

	for k, v := range extraHeaders {
		metadataRecord.Header.Set(k, v)
	}

	// Write the payload
	if payloadString != "" {
		metadataRecord.Content.Write([]byte(payloadString))
	} else if payloadReader != nil {
		_, err := io.Copy(metadataRecord.Content, payloadReader)
		if err != nil {
			panic(err)
		}
	} else {
		panic("no payload provided")
	}

	// Add it to the batch
	batch := NewRecordBatch(make(chan struct{}, 1))
	batch.Records = append(batch.Records, metadataRecord)

	c.WARCWriter <- batch

	// Wait for the record to be written
	<-batch.FeedbackChan
}
