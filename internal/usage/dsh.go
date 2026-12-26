package usage

import (
	"context"
	"net/http"
	"os"
	"strings"
	"time"
)

const deepseekAPI = "https://api.deepseek.com"

// DSH reads DeepSeek's balance with the key in KeyFile. An empty path is
// disabled and does not open a file. On Unix a file the group or others
// can read is refused before it is read.
type DSH struct {
	KeyFile string
	BaseURL string
	HTTP    *http.Client
	Now     func() time.Time
}

type dsBalance struct {
	IsAvailable  bool `json:"is_available"`
	BalanceInfos []struct {
		Currency        string `json:"currency"`
		TotalBalance    flex   `json:"total_balance"`
		GrantedBalance  flex   `json:"granted_balance"`
		ToppedUpBalance flex   `json:"topped_up_balance"`
	} `json:"balance_infos"`
}

// Fetch asks GET /user/balance. The key never leaves this function except
// as the Authorization header of that one request.
func (d DSH) Fetch(ctx context.Context) Report {
	now := nowOf(d.Now)
	rep := Report{App: "dsh", FetchedAt: now, Source: SourceDeepSeek}
	if strings.TrimSpace(d.KeyFile) == "" {
		rep.Error = ErrDisabled
		rep.Source = ""
		return Sanitize(rep)
	}
	key, fault := readKeyFile(d.KeyFile)
	if fault != "" {
		rep.Error = fault
		rep.Source = ""
		return Sanitize(rep)
	}
	base := d.BaseURL
	if base == "" {
		base = deepseekAPI
	}
	var bal dsBalance
	if err := doJSON(ctx, d.HTTP, http.MethodGet, joinURL(base, "user/balance"), key, nil, nil, &bal); err != nil {
		rep.Error = faultOf(err)
		rep.Source = ""
		return Sanitize(rep)
	}
	for _, info := range bal.BalanceInfos {
		cur := strings.ToUpper(oneLine(info.Currency, 8))
		add := func(label string, v flex) {
			if !v.OK {
				return
			}
			rep.Balances = append(rep.Balances, Balance{Label: label, Amount: v.V, Currency: cur})
		}
		add("余额", info.TotalBalance)
		add("赠额", info.GrantedBalance)
		add("充值", info.ToppedUpBalance)
	}
	if len(rep.Balances) == 0 {
		rep.Error = ErrUnavailable
		rep.Source = ""
	}
	return Sanitize(rep)
}

func readKeyFile(path string) (string, string) {
	fi, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return "", ErrNotLoggedIn
	}
	if err != nil || !fi.Mode().IsRegular() {
		return "", ErrUnavailable
	}
	if groupReadable(fi.Mode()) {
		return "", ErrRejected
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", ErrUnavailable
	}
	key := strings.TrimSpace(string(b))
	if key == "" || strings.ContainsAny(key, "\r\n") {
		return "", ErrNotLoggedIn
	}
	return key, ""
}
