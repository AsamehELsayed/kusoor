package broker

import "fmt"

// Price is the fake market's current price in piastres per share.
func (f *Fake) Price(ticker string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.prices[ticker]
	if !ok {
		return 0, fmt.Errorf("broker: no price for %s", ticker)
	}
	return p, nil
}
