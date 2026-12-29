package runs

func fallback(value, other string) string {
	if value == "" {
		return other
	}
	return value
}
