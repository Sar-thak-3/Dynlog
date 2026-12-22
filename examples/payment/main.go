package main

import (
	"fmt"
	"os"
	"time"
)

type Request struct {
	UserID int64
	Amount int64
}

type User struct {
	ID   int64
	Name string
}

func getUser(id int64) *User {
	return &User{ID: id, Name: fmt.Sprintf("user-%d", id)}
}

func getBalance(user *User) int64 {
	return user.ID*100 + 500
}

func makePayment(user *User, amount int64) error {
	_ = user
	_ = amount
	return nil
}

func ProcessPayment(req Request) error {
	user := getUser(req.UserID)
	balance := getBalance(user)

	if balance < req.Amount {
		return fmt.Errorf("insufficient balance")
	}

	return makePayment(user, req.Amount)
}

func main() {
	// Set DYNLOG_DEMO_DELAY=5s to leave time to activate a probe over HTTP.
	if delay := os.Getenv("DYNLOG_DEMO_DELAY"); delay != "" {
		if parsed, err := time.ParseDuration(delay); err == nil {
			time.Sleep(parsed)
		}
	}
	req := Request{UserID: 42, Amount: 1000}
	if err := ProcessPayment(req); err != nil {
		fmt.Println("payment failed:", err)
	} else {
		fmt.Println("payment accepted")
	}
	time.Sleep(300 * time.Millisecond) // allow async DynLog event writer to flush
}
