// SPDX-License-Identifier: Apache-2.0

package types

// Capabilities says which parts of the contract the harness has. A false
// field means the harness has no such concept: the matching methods are not
// called and the matching events never arrive.
type Capabilities struct {
	// DeliverIntoRunningTurn is true when a message can be delivered into
	// the main thread's running turn (Deliver).
	DeliverIntoRunningTurn bool
	// ChildThreads is true when the harness has child threads: subagents,
	// workflows or workflow agents (StopThread; children in Work).
	ChildThreads bool
	// HarnessTurns is true when the harness starts main-thread turns by
	// itself (OriginHarness).
	HarnessTurns bool
	// Tasks is true when the harness has background tasks (Work, StopTask).
	Tasks bool
	// Attachments are the media types the harness takes natively in a user
	// message, in a new turn and in Deliver alike. An attachment of another
	// type, or over its type's MaxSize, reaches the harness only as its
	// path in the message's text.
	Attachments []NativeAttachment
}

// NativeAttachment is one media type a harness takes natively.
type NativeAttachment struct {
	// MediaType is a lowercase type/subtype.
	MediaType string
	// MaxSize is the largest file in bytes the harness takes natively. 0
	// means the harness takes any size and handles a large one itself.
	MaxSize int64
	// Inline is true when the harness takes the file's bytes, which the
	// daemon then reads into Attachment.Data. False when it takes only the
	// path, and Data is nil.
	Inline bool
}

// ImageMediaTypes are the image types every harness takes natively.
var ImageMediaTypes = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}
