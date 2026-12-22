package main

type Store[T any] struct{ value T }

func (s *Store[T]) Set(_ int, value T) {
	s.value = value
}

func (s *Store[T]) Get() T {
	result := s.value
	return result
}

func sum(_ int, values ...int) int {
	total := 0
	for _, value := range values {
		total += value
	}
	return total
}

func NewValue[T any]() *T {
	var zero T
	return &zero
}

func main() {
	store := &Store[string]{}
	store.Set(1, "ok")
	_ = store.Get()
	_ = sum(0, 1, 2, 3)
	_ = NewValue[int]()
}
