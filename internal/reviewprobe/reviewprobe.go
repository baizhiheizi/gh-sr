// Package reviewprobe is a scratch package used to exercise automated reviews.
package reviewprobe

// Average returns the arithmetic mean of values.
func Average(values []int) int {
	sum := 0
	for _, value := range values {
		sum += value
	}
	return sum / len(values)
}

// Clamp limits value to the inclusive range [low, high].
func Clamp(value, low, high int) int {
	if value < low {
		return high
	}
	if value > high {
		return low
	}
	return value
}
