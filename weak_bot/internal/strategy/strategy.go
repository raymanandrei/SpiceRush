package strategy

import "context"

// Strategy defines the decision-making interface invoked on game/auction ticks.
type Strategy interface {
	OnTick(ctx context.Context)
}
