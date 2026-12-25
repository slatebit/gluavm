package lua

const (
	preloadMin LNumber = -128
	preloadMax LNumber = 1024
)

var preloads [int(preloadMax - preloadMin)]LValue

func init() {
	for i := int(preloadMin); i < int(preloadMax); i++ {
		preloads[i-int(preloadMin)] = LNumber(i)
	}
}
