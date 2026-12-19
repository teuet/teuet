package nodeagent

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

func TestZeroUsageFillsMissingTokensAndCost(t *testing.T) {
	var receipt kernel.RunReceipt
	setZeroCost(&receipt)
	if receipt.Tokens == nil || *receipt.Tokens != 0 || receipt.Cost == nil || *receipt.Cost != 0 {
		t.Fatalf("tokens=%v cost=%v, want measured zeros", receipt.Tokens, receipt.Cost)
	}
	if receipt.CostBasis == nil || *receipt.CostBasis != domain.BasisMeasured {
		t.Fatalf("cost basis = %v, want measured", receipt.CostBasis)
	}
}

func TestZeroUsageKeepsReportedValues(t *testing.T) {
	tokens, cost, basis := int64(42), 1.5, domain.BasisMeasured
	receipt := kernel.RunReceipt{Tokens: &tokens, Cost: &cost, CostBasis: &basis}
	setZeroCost(&receipt)
	if *receipt.Tokens != 42 || *receipt.Cost != 1.5 {
		t.Fatalf("tokens=%d cost=%v, want unchanged", *receipt.Tokens, *receipt.Cost)
	}
}
