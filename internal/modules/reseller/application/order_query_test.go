package application

import (
	"errors"
	"testing"

	orderdomain "github.com/dujiao-next/internal/modules/order/domain"

	resellercontract "github.com/dujiao-next/internal/modules/reseller/contract"

	resellerdomain "github.com/dujiao-next/internal/modules/reseller/domain"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/shopspring/decimal"
)

func TestNeutralProfitStatusUnavailableWhenIneligible(t *testing.T) {
	status := neutralProfitStatus(resellerdomain.OrderSnapshot{
		ProfitEligible: false,
		ProfitAmount:   money.FromDecimal(decimal.NewFromInt(10)),
	}, orderdomain.Order{Status: constants.OrderStatusPaid}, nil)
	if status != resellercontract.ProfitStatusUnavailable {
		t.Fatalf("expected unavailable, got %s", status)
	}
}

func TestMaskBuyerEmail(t *testing.T) {
	if got := maskBuyerEmail("ashang@example.com"); got != "a***@example.com" {
		t.Fatalf("unexpected mask: %s", got)
	}
}

func TestOrderQueryServiceRejectsInactiveProfile(t *testing.T) {
	svc := NewOrderQueryService(orderQueryStoreStub{profile: &resellerdomain.Profile{
		ID:     1,
		UserID: 9,
		Status: resellerdomain.ProfileStatusDisabled,
	}})
	_, _, err := svc.ListUserOrders(9, resellercontract.OrderListInput{Page: 1, PageSize: 10})
	if err != resellercontract.ErrProfileInactive {
		t.Fatalf("expected profile inactive, got %v", err)
	}
}

type orderQueryStoreStub struct {
	profile *resellerdomain.Profile
}

func (s orderQueryStoreStub) GetProfileByUserID(userID uint) (*resellerdomain.Profile, error) {
	return s.profile, nil
}
func (s orderQueryStoreStub) GetProfileByID(id uint) (*resellerdomain.Profile, error) {
	return s.profile, nil
}
func (s orderQueryStoreStub) ListOrderSnapshotsByReseller(filter resellercontract.OrderSnapshotListFilter) ([]resellercontract.OrderSnapshotRow, int64, error) {
	return nil, 0, nil
}
func (s orderQueryStoreStub) StatsOrderSnapshotsByReseller(filter resellercontract.OrderSnapshotListFilter) (resellercontract.OrderStatsRow, error) {
	return resellercontract.OrderStatsRow{}, nil
}
func (s orderQueryStoreStub) GetOrderSnapshotByResellerOrderNo(resellerID uint, orderNo string) (*resellercontract.OrderSnapshotRow, error) {
	return nil, nil
}

// 会员供货价明显低于零售价、且无任何加价规则（继承零售价）时，不应因最大加价比例被判无效。
func TestValidateResolvedUnitAmountInheritIgnoresMaxMarkup(t *testing.T) {
	profile := &resellerdomain.Profile{MaxMarkupPercent: money.FromDecimal(decimal.NewFromInt(30))}
	retail := decimal.NewFromInt(100)
	supply := decimal.NewFromInt(70)

	price, rule, err := ResolveUnitAmount(profile, nil, nil, supply, retail)
	if err != nil {
		t.Fatal(err)
	}
	if rule.Source != RuleSourceInherit || !price.Equal(retail) {
		t.Fatalf("expected inherit at retail, got price=%s rule=%+v", price, rule)
	}
	if err := ValidateResolvedUnitAmount(profile, nil, supply, price, rule); err != nil {
		t.Fatalf("inherit pricing must not be capped by max markup: %v", err)
	}
	// 旧校验方式会误判，作为对照。
	if err := ValidateUnitAmount(profile, nil, supply, price); !errors.Is(err, resellercontract.ErrMarkupExceeded) {
		t.Fatalf("expected legacy check to report markup exceeded, got %v", err)
	}
}

// 分销商自行设置的加价仍受最大加价比例限制，继承模式也仍不得低于成本/底价。
func TestValidateResolvedUnitAmountStillEnforcesExplicitMarkupAndFloor(t *testing.T) {
	profile := &resellerdomain.Profile{MaxMarkupPercent: money.FromDecimal(decimal.NewFromInt(30))}
	supply := decimal.NewFromInt(70)
	setting := resellerdomain.ProductSetting{
		PricingMode:   resellerdomain.PricingModeMarkupPercent,
		MarkupPercent: money.FromDecimal(decimal.NewFromInt(40)),
	}
	price, rule, err := ResolveUnitAmount(profile, &setting, nil, supply, decimal.NewFromInt(100))
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateResolvedUnitAmount(profile, nil, supply, price, rule); !errors.Is(err, resellercontract.ErrMarkupExceeded) {
		t.Fatalf("explicit 40%% markup over a 30%% cap must fail, got %v", err)
	}

	inherit := PricingRule{Mode: resellerdomain.PricingModeInherit, Source: RuleSourceInherit}
	if err := ValidateResolvedUnitAmount(profile, nil, supply, decimal.NewFromInt(60), inherit); !errors.Is(err, resellercontract.ErrPriceBelowBase) {
		t.Fatalf("inherit price below supply must still fail, got %v", err)
	}
}
