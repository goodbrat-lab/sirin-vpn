package bot

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tele "gopkg.in/telebot.v3"
)

// fakeContext — минимальный mock tele.Context для тестирования обработчиков бота.
type fakeContext struct {
	tele.Context
	sender     *tele.User
	data       string
	text       string
	callback   *tele.Callback
	preCheck   *tele.PreCheckoutQuery
	message    *tele.Message
	sentTexts  []string
	respAlerts []*tele.CallbackResponse
	acceptErr  []string
	accepted   bool
}

func (f *fakeContext) Sender() *tele.User                     { return f.sender }
func (f *fakeContext) Recipient() tele.Recipient              { return f.sender }
func (f *fakeContext) Data() string                           { return f.data }
func (f *fakeContext) Text() string                           { return f.text }
func (f *fakeContext) Callback() *tele.Callback               { return f.callback }
func (f *fakeContext) PreCheckoutQuery() *tele.PreCheckoutQuery { return f.preCheck }
func (f *fakeContext) Message() *tele.Message                 { return f.message }
func (f *fakeContext) Send(what interface{}, opts ...interface{}) error {
	if s, ok := what.(string); ok {
		f.sentTexts = append(f.sentTexts, s)
	}
	return nil
}
func (f *fakeContext) Respond(resp ...*tele.CallbackResponse) error {
	if len(resp) > 0 && resp[0] != nil {
		f.respAlerts = append(f.respAlerts, resp[0])
	}
	return nil
}
func (f *fakeContext) Accept(errorMessage ...string) error {
	f.accepted = true
	f.acceptErr = append(f.acceptErr, errorMessage...)
	return nil
}

func newTestBot(t *testing.T, adminID int64, apiURL string) *Bot {
	t.Helper()
	dir := t.TempDir()
	st, err := NewStorage(filepath.Join(dir, "bot_users.json"))
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	cs, err := NewClientsStorage(filepath.Join(dir, "clients.json"))
	if err != nil {
		t.Fatalf("NewClientsStorage: %v", err)
	}
	cfg := &Config{
		AdminID:       adminID,
		APIURL:        apiURL,
		APIAdminToken: "test-token",
	}
	return &Bot{
		cfg:            cfg,
		storage:        st,
		clientsStorage: cs,
		api:            NewAPIClient(apiURL, "test-token"),
		pendingDeletes: make(map[string]pendingDelete),
	}
}

func TestSafePrefix(t *testing.T) {
	if got := safePrefix("", 8); got != "" {
		t.Fatalf("empty: got %q", got)
	}
	if got := safePrefix("abc", 8); got != "abc" {
		t.Fatalf("short: got %q", got)
	}
	if got := safePrefix("12345678", 8); got != "12345678" {
		t.Fatalf("exact: got %q", got)
	}
	if got := safePrefix("1234567890", 8); got != "12345678" {
		t.Fatalf("long: got %q", got)
	}
	if got := safePrefix("12345678", 0); got != "" {
		t.Fatalf("zero: got %q", got)
	}
}

func TestHandleNewKey_DoesNotOverwriteAdminKey(t *testing.T) {
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"key": "new-client-uuid-9999",
		})
	}))
	defer apiSrv.Close()

	const adminID int64 = 100
	b := newTestBot(t, adminID, apiSrv.URL)

	// У админа уже есть собственный ключ
	if err := b.storage.Set(UserKey{
		TelegramID: adminID,
		UUID:       "admin-personal-uuid-1111",
		Name:       "Admin Personal",
		CreatedAt:  time.Now().Unix(),
	}); err != nil {
		t.Fatalf("Set admin key: %v", err)
	}

	ctx := &fakeContext{
		sender: &tele.User{ID: adminID},
		data:   "Client Name 30",
	}
	if err := b.handleNewKey(ctx); err != nil {
		t.Fatalf("handleNewKey: %v", err)
	}

	uk, ok := b.storage.Get(adminID)
	if !ok {
		t.Fatal("admin UserKey disappeared")
	}
	if uk.UUID != "admin-personal-uuid-1111" {
		t.Fatalf("admin UUID was overwritten: got %q, want %q", uk.UUID, "admin-personal-uuid-1111")
	}
}

func TestStarsOwnershipCheck(t *testing.T) {
	b := newTestBot(t, 999, "http://127.0.0.1:0")

	// Создаём клиента, принадлежащего user 101
	ownerUUID := "owner-uuid-12345678"
	if err := b.storage.Set(UserKey{TelegramID: 101, UUID: ownerUUID, Name: "Owner", CreatedAt: time.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	b.clientsStorage.mu.Lock()
	b.clientsStorage.data.Clients[ownerUUID] = &Client{UUID: ownerUUID, Name: "Owner", CreatedAt: time.Now()}
	_ = b.clientsStorage.saveLocked()
	b.clientsStorage.mu.Unlock()

	// 1. Чужой пользователь (202) пытается купить stars_buy для ownerUUID -> отказ
	ctxBuyAlien := &fakeContext{
		sender:   &tele.User{ID: 202},
		callback: &tele.Callback{Data: "stars_buy:1m:" + ownerUUID},
	}
	if err := b.handleCallback(ctxBuyAlien); err != nil {
		t.Fatalf("handleCallback: %v", err)
	}
	if len(ctxBuyAlien.respAlerts) == 0 || !strings.Contains(ctxBuyAlien.respAlerts[0].Text, "Доступ запрещён") {
		t.Fatalf("expected access denied alert for alien stars_buy, got %+v", ctxBuyAlien.respAlerts)
	}

	// 2. Чужой пользователь (202) в handleCheckout с чужим UUID -> отказ
	ctxChkAlien := &fakeContext{
		sender: &tele.User{ID: 202},
		preCheck: &tele.PreCheckoutQuery{
			Sender:   &tele.User{ID: 202},
			Currency: "XTR",
			Total:    75,
			Payload:  "sirin_stars:" + ownerUUID + ":1m:30:1700000000",
		},
	}
	if err := b.handleCheckout(ctxChkAlien); err != nil {
		t.Fatalf("handleCheckout alien: %v", err)
	}
	if len(ctxChkAlien.acceptErr) == 0 || ctxChkAlien.acceptErr[0] == "" {
		t.Fatalf("expected checkout rejection for non-owner, got %+v", ctxChkAlien.acceptErr)
	}

	// 3. Владелец (101) в handleCheckout со своим UUID -> успех (пустой acceptErr)
	ctxChkOwner := &fakeContext{
		sender: &tele.User{ID: 101},
		preCheck: &tele.PreCheckoutQuery{
			Sender:   &tele.User{ID: 101},
			Currency: "XTR",
			Total:    75,
			Payload:  "sirin_stars:" + ownerUUID + ":1m:30:1700000000",
		},
	}
	if err := b.handleCheckout(ctxChkOwner); err != nil {
		t.Fatalf("handleCheckout owner: %v", err)
	}
	if !ctxChkOwner.accepted || len(ctxChkOwner.acceptErr) != 0 {
		t.Fatalf("expected checkout accept for owner, got accepted=%v errs=%v", ctxChkOwner.accepted, ctxChkOwner.acceptErr)
	}

	// 4. Новый пользователь (303) в handleCheckout с "new" -> успех
	ctxChkNew := &fakeContext{
		sender: &tele.User{ID: 303},
		preCheck: &tele.PreCheckoutQuery{
			Sender:   &tele.User{ID: 303},
			Currency: "XTR",
			Total:    75,
			Payload:  "sirin_stars:new:1m:30:1700000000",
		},
	}
	if err := b.handleCheckout(ctxChkNew); err != nil {
		t.Fatalf("handleCheckout new: %v", err)
	}
	if !ctxChkNew.accepted || len(ctxChkNew.acceptErr) != 0 {
		t.Fatalf("expected checkout accept for new, got accepted=%v errs=%v", ctxChkNew.accepted, ctxChkNew.acceptErr)
	}
}

func TestHandlePayment_StarsIdempotency(t *testing.T) {
	b := newTestBot(t, 0, "http://127.0.0.1:0")

	userUUID := "pay-uuid-12345678"
	exp := time.Now().Add(10 * 24 * time.Hour).Truncate(time.Second)
	b.clientsStorage.mu.Lock()
	b.clientsStorage.data.Clients[userUUID] = &Client{
		UUID:      userUUID,
		Name:      "PayUser",
		CreatedAt: time.Now(),
		ExpiresAt: &exp,
	}
	_ = b.clientsStorage.saveLocked()
	b.clientsStorage.mu.Unlock()

	makeCtx := func() *fakeContext {
		return &fakeContext{
			sender: &tele.User{ID: 505, FirstName: "Pay", LastName: "User"},
			message: &tele.Message{
				Payment: &tele.Payment{
					Currency:         "XTR",
					Total:            75,
					Payload:          "sirin_stars:" + userUUID + ":1m:30:1700000000",
					TelegramChargeID: "tg_charge_unique_001",
				},
			},
		}
	}

	// Первый платёж: должен продлить на 30 дней
	if err := b.handlePayment(makeCtx()); err != nil {
		t.Fatalf("first handlePayment: %v", err)
	}
	afterFirst, _ := b.clientsStorage.Get(userUUID)
	if afterFirst.ExpiresAt == nil {
		t.Fatal("expected ExpiresAt after first payment")
	}
	firstExp := *afterFirst.ExpiresAt

	// Повторная доставка того же TelegramChargeID: НЕ должна повторно добавлять дни
	if err := b.handlePayment(makeCtx()); err != nil {
		t.Fatalf("second handlePayment: %v", err)
	}
	afterSecond, _ := b.clientsStorage.Get(userUUID)
	if !afterSecond.ExpiresAt.Equal(firstExp) {
		t.Fatalf("duplicate charge double-credited days: first=%v second=%v", firstExp, *afterSecond.ExpiresAt)
	}
}
