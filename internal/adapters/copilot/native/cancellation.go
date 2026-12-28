package native

import "github.com/GuanceCloud/obs-agent-connector/internal/core/model"

// CancelledOperationAttribute records explicit native cancellation evidence on
// the affected invocation or operation, independently of content capture.
const CancelledOperationAttribute = "copilot.operation.cancelled"

// GTrace keeps cancellation in final_status/reason while its common result
// dimension is ok/error. The wire status must agree with that result without
// inventing an exception type just to make the backend display a failure.
func annotateCancellation(span *model.Span) {
	span.Attributes["status"] = "error"
	span.Attributes[CancelledOperationAttribute] = true
	span.Status.Code = "STATUS_CODE_ERROR"
}
