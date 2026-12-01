package application

import (
	"fmt"
	"strings"
	"time"

	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"

	orderdomain "github.com/dujiao-next/internal/modules/order/domain"

	resellercontract "github.com/dujiao-next/internal/modules/reseller/contract"

	resellerdomain "github.com/dujiao-next/internal/modules/reseller/domain"

	"github.com/dujiao-next/internal/logger"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/shopspring/decimal"
)

func (s *AccountingLedgerService) GetSettlementSetting() (*resellerdomain.SettlementSetting, error) {
	return readSettlementSetting(s.store, s.confirmDays)
}

func readSettlementSetting(store interface {
	GetSettlementSetting() (*resellerdomain.SettlementSetting, error)
}, fallback int) (*resellerdomain.SettlementSetting, error) {
	setting, err := store.GetSettlementSetting()
	if err != nil {
		return nil, err
	}
	if setting == nil {
		return &resellerdomain.SettlementSetting{ID: 1, ConfirmDays: fallback}, nil
	}
	if setting.ConfirmDays < 0 || setting.ConfirmDays > maxSettlementConfirmDays {
		return nil, resellercontract.ErrWithdrawAmountInvalid
	}
	if setting.ConfirmDays < minSettlementConfirmDays {
		// 历史上允许保存 0（即时可提现）；按下限处理，避免利润在退款窗口内就被提走。
		clamped := *setting
		clamped.ConfirmDays = minSettlementConfirmDays
		return &clamped, nil
	}
	return setting, nil
}

// 结算确认天数下限为 1：利润在支付回调时入账，不等发货/退款窗口；0 天会让分销商在订单退款前提走利润，
// 退款后余额变负、已打款无法追回，差额由平台承担。
const (
	minSettlementConfirmDays = 1
	maxSettlementConfirmDays = 3650
)

func (s *AccountingLedgerService) UpdateSettlementSetting(days int) (*resellerdomain.SettlementSetting, error) {
	if days < minSettlementConfirmDays || days > maxSettlementConfirmDays {
		return nil, resellercontract.ErrWithdrawAmountInvalid
	}
	setting := &resellerdomain.SettlementSetting{ID: 1, ConfirmDays: days, UpdatedAt: time.Now()}
	if err := s.store.SaveSettlementSetting(setting); err != nil {
		return nil, err
	}
	return setting, nil
}

// AccountingLedgerService 分销利润入账、退款扣减与到期确认用例。
type AccountingLedgerService struct {
	store       resellercontract.AccountingLedgerStore
	confirmDays int
}

func NewAccountingLedgerService(store resellercontract.AccountingLedgerStore, confirmDays int) *AccountingLedgerService {
	if confirmDays < minSettlementConfirmDays {
		confirmDays = minSettlementConfirmDays
	}
	if confirmDays > maxSettlementConfirmDays {
		confirmDays = maxSettlementConfirmDays
	}
	return &AccountingLedgerService{store: store, confirmDays: confirmDays}
}

// PostOrderProfit 在调用方已开启的事务 store 上写入订单利润流水。
func (s *AccountingLedgerService) PostOrderProfit(store resellercontract.AccountingLedgerStore, order *orderdomain.Order, payment *paymentdomain.Payment) error {
	if s == nil || store == nil || order == nil || order.ID == 0 {
		return nil
	}
	if order.ResellerID == nil || *order.ResellerID == 0 {
		return nil
	}
	snapshot, err := store.GetOrderSnapshotByOrderID(order.ID)
	if err != nil {
		return err
	}
	if snapshot == nil {
		logger.Warnw("reseller_accounting_missing_snapshot_skip", "order_id", order.ID, "order_no", order.OrderNo)
		return nil
	}
	if !snapshot.ProfitEligible {
		return nil
	}
	profit := snapshot.ProfitAmount.Decimal.Round(2)
	if profit.LessThanOrEqual(decimal.Zero) {
		return nil
	}
	now := time.Now()
	// Read through the caller's transaction, never through the global connection.
	setting, err := readSettlementSetting(store, s.confirmDays)
	if err != nil {
		return err
	}
	availableAt := now.AddDate(0, 0, setting.ConfirmDays)
	orderID := order.ID
	metadata := jsonmap.JSON{
		"order_no":            order.OrderNo,
		"reseller_domain":     snapshot.Domain,
		"wallet_paid_amount":  order.WalletPaidAmount.String(),
		"online_paid_amount":  order.OnlinePaidAmount.String(),
		"snapshot_id":         snapshot.ID,
		"profit_block_reason": snapshot.ProfitBlockReason,
	}
	if payment != nil {
		metadata["payment_id"] = payment.ID
		metadata["payment_channel_id"] = payment.ChannelID
		metadata["payment_amount"] = payment.Amount.String()
		metadata["payment_status"] = payment.Status
	}
	entry := &resellerdomain.LedgerEntry{
		ResellerID:     snapshot.ResellerID,
		OrderID:        &orderID,
		Type:           resellerdomain.LedgerTypeOrderProfit,
		Amount:         money.FromDecimal(profit),
		Currency:       strings.TrimSpace(snapshot.Currency),
		IdempotencyKey: fmt.Sprintf("order_profit:%d", order.ID),
		MetadataJSON:   metadata,
		Status:         resellerdomain.LedgerStatusPendingConfirm,
		AvailableAt:    &availableAt,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if entry.Currency == "" {
		entry.Currency = strings.TrimSpace(order.Currency)
	}
	if entry.Currency == "" {
		return resellercontract.ErrLedgerInvalidSnapshot
	}
	created, err := store.CreateLedgerEntryIfNotExists(entry)
	if err != nil {
		return err
	}
	if !created {
		return nil
	}
	return RefreshBalanceAccount(store, snapshot.ResellerID, entry.Currency, now)
}

// PostOrderProfitForOrder 在订单状态流转事务中入账分销利润。
// 订单用例不需要感知尚未迁移的支付持久化实体。
func (s *AccountingLedgerService) PostOrderProfitForOrder(store resellercontract.AccountingLedgerStore, order *orderdomain.Order) error {
	return s.PostOrderProfit(store, order, nil)
}

// ConfirmDueLedgerEntries 将到期待确认流水转为可用并刷新余额缓存。
func (s *AccountingLedgerService) ConfirmDueLedgerEntries(now time.Time) (int64, error) {
	if s == nil || s.store == nil {
		return 0, nil
	}
	var affected int64
	err := s.store.WithinLedgerTransaction(func(store resellercontract.AccountingLedgerStore) error {
		scopes, err := store.ListDueLedgerScopes(now)
		if err != nil {
			return err
		}
		marked, err := store.MarkDueLedgerEntriesAvailable(now)
		if err != nil {
			return err
		}
		affected = marked
		for _, scope := range scopes {
			if err := RefreshBalanceAccount(store, scope.ResellerID, scope.Currency, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return affected, nil
}
