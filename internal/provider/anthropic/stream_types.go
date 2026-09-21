package anthropic

// streamEvent is the union of every Anthropic SSE payload we care about.
// Fields are populated according to Type; the rest stay zero.
type streamEvent struct {
	Type string `json:"type"`

	// message_start
	Message *Response `json:"message,omitempty"`

	// content_block_delta
	Index int         `json:"index"`
	Delta *eventDelta `json:"delta,omitempty"`

	// message_delta
	Usage *Usage `json:"usage,omitempty"`

	// error
	Error *ErrorDetail `json:"error,omitempty"`
}

// eventDelta is shared by content_block_delta (Type/Text) and
// message_delta (StopReason/StopSequence).
type eventDelta struct {
	Type         string  `json:"type,omitempty"`
	Text         string  `json:"text,omitempty"`
	StopReason   string  `json:"stop_reason,omitempty"`
	StopSequence *string `json:"stop_sequence,omitempty"`
}
