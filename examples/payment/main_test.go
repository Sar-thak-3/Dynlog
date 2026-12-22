package main

import "testing"

func BenchmarkProcessPayment(b *testing.B) {
	req := Request{UserID: 42, Amount: 1000}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := ProcessPayment(req); err != nil {
			b.Fatal(err)
		}
	}
}
