// Package rolesamples exposes the reviewed-in-source examples for local, opt-in trials.
package rolesamples

import _ "embed"

//go:embed presales/SOUL.md
var Presales string

//go:embed delivery-review/SOUL.md
var DeliveryReview string
