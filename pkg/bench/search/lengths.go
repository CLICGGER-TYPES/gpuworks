package search

// WithLengthDefaults fills only omitted search dimensions. Explicit search
// lengths remain authoritative when scanning more than one workload size.
func (d Document) WithLengthDefaults(input, output int) Document {
	if len(d.ISL) == 0 && input > 0 {
		d.ISL = []int{input}
	}
	if len(d.OSL) == 0 && output > 0 {
		d.OSL = []int{output}
	}
	return d
}
