package lua

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

var ioFuncs = map[string]LGFunction{
	"close":   ioClose,
	"flush":   ioFlush,
	"lines":   ioLines,
	"input":   ioInput,
	"output":  ioOutput,
	"open":    ioOpenFile,
	"popen":   ioPopen,
	"read":    ioRead,
	"type":    ioType,
	"tmpfile": ioTmpFile,
	"write":   ioWrite,
}

const lFileClass = "FILE*"

type flushableWriter interface {
	io.Writer
	Flush() error
}

type lineBufferedWriter struct {
	bw *bufio.Writer
}

func newLineBufferedWriter(w io.Writer, size int) *lineBufferedWriter {
	return &lineBufferedWriter{bw: bufio.NewWriterSize(w, size)}
}

func (lw *lineBufferedWriter) Write(p []byte) (int, error) {
	n, err := lw.bw.Write(p)
	if err != nil {
		return n, err
	}
	if bytes.IndexByte(p[:n], '\n') >= 0 {
		if ferr := lw.bw.Flush(); ferr != nil {
			return n, ferr
		}
	}
	return n, nil
}

func (lw *lineBufferedWriter) WriteString(s string) (int, error) {
	n, err := lw.bw.WriteString(s)
	if err != nil {
		return n, err
	}
	if strings.IndexByte(s[:n], '\n') >= 0 {
		if ferr := lw.bw.Flush(); ferr != nil {
			return n, ferr
		}
	}
	return n, nil
}

func (lw *lineBufferedWriter) Flush() error {
	return lw.bw.Flush()
}

type lFile struct {
	fp        *os.File
	pp        *exec.Cmd
	kind      lFileType
	rawName   string
	name      string
	tempPath  string
	rawWriter io.Writer
	pipeStdin io.WriteCloser
	writer    io.Writer
	reader    *bufio.Reader
	stdout    io.ReadCloser
	closed    bool
	numBuf    [64]byte
}

type lFileType int

const (
	lFileFile lFileType = iota
	lFileProcess
)

const fileDefOutIndex = 1
const fileDefInIndex = 2
const fileDefaultWriteBuffer = 4096
const fileDefaultReadBuffer = 4096
const fileMaxWriteBuffer = 1 << 20

func checkFile(L *LState) *lFile {
	ud := L.CheckUserData(1)
	if file, ok := ud.Value.(*lFile); ok && file != nil {
		return file
	}
	L.ArgError(1, "file expected")
	return nil
}

func errorIfFileIsClosed(L *LState, file *lFile) {
	if file.closed {
		L.ArgError(1, "file is closed")
	}
}

func newFile(L *LState, file *os.File, path string, flag int, perm os.FileMode, writable, readable bool) (*LUserData, error) {
	ud := L.NewUserData()
	var err error
	if file == nil {
		file, err = os.OpenFile(path, flag, perm)
		if err != nil {
			return nil, err
		}
	}
	lfile := &lFile{
		fp:      file,
		kind:    lFileFile,
		rawName: file.Name(),
	}
	ud.Value = lfile
	if writable {
		lfile.rawWriter = file
		lfile.writer = file
	}
	if readable {
		lfile.reader = bufio.NewReaderSize(file, fileDefaultReadBuffer)
	}
	L.SetMetatable(ud, L.GetTypeMetatable(lFileClass))
	return ud, nil
}

func newNilStdFile(L *LState, name string) *LUserData {
	ud := L.NewUserData()
	ud.Value = &lFile{
		kind:    lFileFile,
		rawName: name,
	}
	L.SetMetatable(ud, L.GetTypeMetatable(lFileClass))
	return ud
}

func newProcess(L *LState, cmd string, writable, readable bool) (*LUserData, error) {
	ud := L.NewUserData()
	c, args := popenArgs(cmd)
	pp := exec.Command(c, args...)
	lfile := &lFile{
		pp:      pp,
		kind:    lFileProcess,
		rawName: pp.Path,
	}
	ud.Value = lfile

	var err error
	if writable {
		var pipe io.WriteCloser
		pipe, err = pp.StdinPipe()
		if err != nil {
			return nil, err
		}
		lfile.pipeStdin = pipe
		lfile.rawWriter = pipe
		lfile.writer = pipe
	}
	if readable {
		var pipe io.ReadCloser
		pipe, err = pp.StdoutPipe()
		if err != nil {
			if lfile.pipeStdin != nil {
				lfile.pipeStdin.Close()
			}
			return nil, err
		}
		lfile.stdout = pipe
		lfile.reader = bufio.NewReaderSize(pipe, fileDefaultReadBuffer)
	}
	if err = pp.Start(); err != nil {
		if lfile.pipeStdin != nil {
			lfile.pipeStdin.Close()
		}
		if lfile.stdout != nil {
			lfile.stdout.Close()
		}
		return nil, err
	}

	L.SetMetatable(ud, L.GetTypeMetatable(lFileClass))
	return ud, nil
}

func (file *lFile) Type() lFileType {
	return file.kind
}

func (file *lFile) Name() string {
	if file.name == "" {
		switch file.kind {
		case lFileFile:
			file.name = fmt.Sprintf("file %s", file.rawName)
		case lFileProcess:
			file.name = fmt.Sprintf("process %s", file.rawName)
		}
	}
	return file.name
}

func (file *lFile) flushWriteBuffer() error {
	if fw, ok := file.writer.(flushableWriter); ok {
		return fw.Flush()
	}
	return nil
}

func (file *lFile) prepareWrite() error {
	if file.reader != nil && file.fp != nil {
		if n := file.reader.Buffered(); n > 0 {
			if _, err := file.fp.Seek(-int64(n), io.SeekCurrent); err != nil {
				return err
			}
		}
		file.reader.Reset(file.fp)
	}
	return nil
}

func getDefaultFileTable(L *LState) *LTable {
	if L.currentFrame == nil || L.currentFrame.Fn == nil {
		L.RaiseError("default file table is not available")
		return nil
	}
	uvs := L.currentFrame.Fn.Upvalues
	if len(uvs) == 0 || uvs[0] == nil {
		L.RaiseError("default file table is missing")
		return nil
	}
	uvVal := uvs[0].valueV()
	if !uvVal.isTable() {
		L.RaiseError("default file table is invalid")
		return nil
	}
	return uvVal.table()
}

func getDefaultFileUD(L *LState, idx int) *LUserData {
	tbl := getDefaultFileTable(L)
	v := tbl.rawGetIntV(idx)
	if !v.isUserData() {
		L.RaiseError("default file is not a file")
		return nil
	}
	ud := v.userData()
	if file, ok := ud.Value.(*lFile); !ok || file == nil {
		L.RaiseError("default file is not a file")
		return nil
	}
	return ud
}

func getDefaultFile(L *LState, idx int) *lFile {
	return getDefaultFileUD(L, idx).Value.(*lFile)
}

func setDefaultFile(L *LState, idx int, ud *LUserData) {
	getDefaultFileTable(L).rawSetIntV(idx, valUserData(ud))
}

func fileIsWritable(L *LState, file *lFile) int {
	if file.writer == nil {
		L.Push(LNil)
		L.Push(LString(fmt.Sprintf("%s is opened for only reading.", file.Name())))
		L.Push(LNumber(1)) // C-Lua compatibility: Original Lua pushes errno to the stack
		return 3
	}
	return 0
}

func fileIsReadable(L *LState, file *lFile) int {
	if file.reader == nil {
		L.Push(LNil)
		L.Push(LString(fmt.Sprintf("%s is opened for only writing.", file.Name())))
		L.Push(LNumber(1)) // C-Lua compatibility: Original Lua pushes errno to the stack
		return 3
	}
	return 0
}

func OpenIo(L *LState) int {
	mod := L.RegisterModule(IoLibName, map[string]LGFunction{}).(*LTable)
	mt := L.NewTypeMetatable(lFileClass)
	mt.RawSetString("__index", mt)
	L.SetFuncs(mt, fileMethods)
	mt.RawSetString("lines", L.NewFunction(fileLines))

	stdDefs := []struct {
		name     string
		file     *os.File
		writable bool
		readable bool
	}{
		{"stdout", os.Stdout, true, false},
		{"stdin", os.Stdin, false, true},
		{"stderr", os.Stderr, true, false},
	}
	for _, finfo := range stdDefs {
		var ud *LUserData
		if finfo.file == nil {
			ud = newNilStdFile(L, finfo.name)
		} else {
			ud, _ = newFile(L, finfo.file, "", 0, os.FileMode(0), finfo.writable, finfo.readable)
		}
		mod.RawSetString(finfo.name, ud)
	}
	uv := L.CreateTable(2, 0)
	uv.RawSetInt(fileDefOutIndex, mod.RawGetString("stdout"))
	uv.RawSetInt(fileDefInIndex, mod.RawGetString("stdin"))
	for name, fn := range ioFuncs {
		mod.RawSetString(name, L.NewClosure(fn, uv))
	}
	mod.RawSetString("lines", L.NewClosure(ioLines, uv))
	// Modifications are being made in-place rather than returned?
	L.Push(mod)
	return 1
}

var fileMethods = map[string]LGFunction{
	"__tostring": fileToString,
	"write":      fileWrite,
	"close":      fileClose,
	"flush":      fileFlush,
	"lines":      fileLines,
	"read":       fileRead,
	"seek":       fileSeek,
	"setvbuf":    fileSetVBuf,
}

func fileToString(L *LState) int {
	file := checkFile(L)
	if file.Type() == lFileFile {
		if file.closed {
			L.Push(LString("file (closed)"))
		} else {
			L.Push(LString("file"))
		}
	} else {
		if file.closed {
			L.Push(LString("process (closed)"))
		} else {
			L.Push(LString("process"))
		}
	}
	return 1
}

func appendLNumber(dst []byte, nm LNumber) []byte {
	if isInteger(nm) {
		return strconv.AppendInt(dst, int64(nm), 10)
	}
	return strconv.AppendFloat(dst, float64(nm), 'g', -1, 64)
}

func writeStringChecked(out io.Writer, s string) error {
	if sw, ok := out.(io.StringWriter); ok {
		n, err := sw.WriteString(s)
		if err != nil {
			return err
		}
		if n != len(s) {
			return io.ErrShortWrite
		}
		return nil
	}
	b := unsafeFastStringToReadOnlyBytes(s)
	n, err := out.Write(b)
	if err != nil {
		return err
	}
	if n != len(b) {
		return io.ErrShortWrite
	}
	return nil
}

func (file *lFile) writeNumberChecked(out io.Writer, nm LNumber) error {
	buf := appendLNumber(file.numBuf[:0], nm)
	n, err := out.Write(buf)
	if err != nil {
		return err
	}
	if n != len(buf) {
		return io.ErrShortWrite
	}
	return nil
}

func fileWriteAux(L *LState, file *lFile, idx int) int {
	errorIfFileIsClosed(L, file)
	if n := fileIsWritable(L, file); n != 0 {
		return n
	}
	var err error
	if err = file.prepareWrite(); err != nil {
		goto errreturn
	}
	{
		top := L.GetTop()
		base := L.currentLocalBase()
		arr := L.reg.array
		out := file.writer
		for i := idx; i <= top; i++ {
			v := arr[base+i-1]
			if v.isString() {
				if err = writeStringChecked(out, v.str()); err != nil {
					goto errreturn
				}
			} else if v.isNumber() {
				if err = file.writeNumberChecked(out, v.number()); err != nil {
					goto errreturn
				}
			} else {
				L.CheckTypes(i, LTNumber, LTString)
				s := LVAsString(L.Get(i))
				// Re-validate state after potentially reentrant external LValue.Type() calls.
				base = L.currentLocalBase()
				arr = L.reg.array
				errorIfFileIsClosed(L, file)
				if n := fileIsWritable(L, file); n != 0 {
					return n
				}
				if err = file.prepareWrite(); err != nil {
					goto errreturn
				}
				out = file.writer
				if err = writeStringChecked(out, s); err != nil {
					goto errreturn
				}
			}
		}
	}
	L.reg.PushV(valTrue)
	return 1
errreturn:
	L.Push(LNil)
	L.Push(LString(err.Error()))
	L.Push(LNumber(1)) // C-Lua compatibility: Original Lua pushes errno to the stack
	return 3
}

func closeFileResources(file *lFile) (int, error) {
	var firstErr error
	if err := file.flushWriteBuffer(); err != nil {
		firstErr = err
	}
	var exitStatus int
	switch file.Type() {
	case lFileFile:
		if file.fp != nil {
			if err := file.fp.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	case lFileProcess:
		if file.pipeStdin != nil {
			if err := file.pipeStdin.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if file.stdout != nil {
			if err := file.stdout.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if file.pp != nil {
			if err := file.pp.Wait(); err != nil {
				if e2, ok := err.(*exec.ExitError); ok {
					if s, ok := e2.Sys().(syscall.WaitStatus); ok {
						exitStatus = s.ExitStatus()
					} else if firstErr == nil {
						firstErr = errors.New("Unimplemented for system where exec.ExitError.Sys() is not syscall.WaitStatus.")
					}
				} else if firstErr == nil {
					firstErr = err
				}
			}
		}
	}
	file.closed = true
	file.writer = nil
	file.rawWriter = nil
	file.pipeStdin = nil
	file.reader = nil
	file.stdout = nil
	return exitStatus, firstErr
}

func unregisterTempFile(G *Global, target *lFile) {
	if G == nil || target == nil {
		return
	}
	for i, lf := range G.tempFiles {
		if lf == target {
			last := len(G.tempFiles) - 1
			G.tempFiles[i] = G.tempFiles[last]
			G.tempFiles[last] = nil
			G.tempFiles = G.tempFiles[:last]
			return
		}
	}
}

func fileCloseAux(L *LState, file *lFile) int {
	if file.closed {
		L.RaiseError("attempt to use a closed file")
		return 0
	}
	tempPath := file.tempPath
	exitStatus, firstErr := closeFileResources(file)
	if tempPath != "" {
		unregisterTempFile(L.G, file)
		_ = os.Remove(tempPath)
		file.tempPath = ""
	}
	if firstErr != nil {
		L.RaiseError("%s", firstErr.Error())
		return 0
	}
	if file.Type() == lFileProcess {
		L.Push(LNumber(exitStatus))
		return 1
	}
	L.Push(LTrue)
	return 1
}

func fileFlushAux(L *LState, file *lFile) int {
	errorIfFileIsClosed(L, file)
	if n := fileIsWritable(L, file); n != 0 {
		return n
	}

	if err := file.flushWriteBuffer(); err != nil {
		L.Push(LNil)
		L.Push(LString(err.Error()))
		return 2
	}
	L.Push(LTrue)
	return 1
}

func fileReadAux(L *LState, file *lFile, idx int) int {
	errorIfFileIsClosed(L, file)
	if n := fileIsReadable(L, file); n != 0 {
		return n
	}
	if err := file.flushWriteBuffer(); err != nil {
		L.Push(LNil)
		L.Push(LString(err.Error()))
		L.Push(LNumber(1))
		return 3
	}
	if L.GetTop() == idx-1 {
		L.Push(LString("*l"))
	}
	var err error
	top := L.GetTop()
	for i := idx; i <= top; i++ {
		switch lv := L.Get(i).(type) {
		case LNumber:
			size := int64(lv)
			if size == 0 {
				_, err = file.reader.ReadByte()
				if err == io.EOF {
					L.Push(LNil)
					goto normalreturn
				}
				if err != nil {
					goto errreturn
				}
				_ = file.reader.UnreadByte()
			}
			var buf []byte
			var iseof bool
			buf, err, iseof = readBufioSize(file.reader, size)
			if iseof {
				L.Push(LNil)
				goto normalreturn
			}
			if err != nil {
				goto errreturn
			}
			L.Push(LString(string(buf)))
		case LString:
			options := L.CheckString(i)
			if len(options) < 2 || options[0] != '*' {
				L.ArgError(i, "invalid options:"+options)
			}
			for _, opt := range options[1:] {
				switch opt {
				case 'n':
					var v LNumber
					_, err = fmt.Fscanf(file.reader, LNumberScanFormat, &v)
					if err == io.EOF {
						L.Push(LNil)
						goto normalreturn
					}
					if err != nil {
						goto errreturn
					}
					L.Push(v)
				case 'a':
					var buf []byte
					buf, err = io.ReadAll(file.reader)
					if err == io.EOF {
						L.Push(emptyLString)
						goto normalreturn
					}
					if err != nil {
						goto errreturn
					}
					L.Push(LString(string(buf)))
				case 'l':
					var line string
					var iseof bool
					line, err, iseof = readLineString(file.reader)
					if iseof {
						L.Push(LNil)
						goto normalreturn
					}
					if err != nil {
						goto errreturn
					}
					L.reg.PushV(valString(line))
				default:
					L.ArgError(2, "invalid options:"+string(opt))
				}
			}
		}
	}
normalreturn:
	return L.GetTop() - top

errreturn:
	L.Push(LNil)
	L.Push(LString(err.Error()))
	L.Push(LNumber(1)) // C-Lua compatibility: Original Lua pushes errno to the stack
	return 3
}

var fileSeekOptions = []string{"set", "cur", "end"}

func fileSeek(L *LState) int {
	file := checkFile(L)
	if file.Type() != lFileFile {
		L.Push(LNil)
		L.Push(LString("can not seek a process."))
		return 2
	}
	errorIfFileIsClosed(L, file)
	if file.fp == nil {
		L.Push(LNil)
		L.Push(LString("file is not seekable"))
		return 2
	}

	top := L.GetTop()
	whence := io.SeekCurrent
	var offset int64
	if top >= 2 && !L.getV(2).isNil() {
		whence = L.CheckOption(2, fileSeekOptions)
	}
	if top >= 3 && !L.getV(3).isNil() {
		offset = L.CheckInt64(3)
	}

	if err := file.flushWriteBuffer(); err != nil {
		L.Push(LNil)
		L.Push(LString(err.Error()))
		return 2
	}

	seekOffset := offset
	if whence == io.SeekCurrent && file.reader != nil {
		buffered := int64(file.reader.Buffered())
		if buffered > 0 {
			if offset < math.MinInt64+buffered {
				L.Push(LNil)
				L.Push(LString("seek offset underflow"))
				return 2
			}
			seekOffset = offset - buffered
		}
	}

	pos, err := file.fp.Seek(seekOffset, whence)
	if err != nil {
		L.Push(LNil)
		L.Push(LString(err.Error()))
		return 2
	}
	if file.reader != nil {
		file.reader.Reset(file.fp)
	}

	L.Push(LNumber(pos))
	return 1
}

func fileWrite(L *LState) int {
	return fileWriteAux(L, checkFile(L), 2)
}

func fileClose(L *LState) int {
	return fileCloseAux(L, checkFile(L))
}

func fileFlush(L *LState) int {
	return fileFlushAux(L, checkFile(L))
}

func readLineString(reader *bufio.Reader) (string, error, bool) {
	line, err := reader.ReadSlice('\n')
	if err == nil {
		n := len(line)
		if n > 0 && line[n-1] == '\n' {
			n--
			if n > 0 && line[n-1] == '\r' {
				n--
			}
		}
		return string(line[:n]), nil, false
	}
	if err == io.EOF {
		if len(line) == 0 {
			return "", nil, true
		}
		return string(line), nil, false
	}
	if err != bufio.ErrBufferFull {
		return "", err, false
	}
	var sb strings.Builder
	sb.Grow(len(line) * 2)
	sb.Write(line)
	for {
		frag, err := reader.ReadSlice('\n')
		if err == nil {
			n := len(frag)
			if n > 0 && frag[n-1] == '\n' {
				n--
				if n > 0 && frag[n-1] == '\r' {
					n--
					sb.Write(frag[:n])
					return sb.String(), nil, false
				}
				if n == 0 {
					s := sb.String()
					if len(s) > 0 && s[len(s)-1] == '\r' {
						s = s[:len(s)-1]
					}
					return s, nil, false
				}
			}
			sb.Write(frag[:n])
			return sb.String(), nil, false
		}
		if err == io.EOF {
			sb.Write(frag)
			return sb.String(), nil, false
		}
		if err != bufio.ErrBufferFull {
			return "", err, false
		}
		sb.Write(frag)
	}
}

type lineIterState struct {
	file    *lFile
	toclose bool
}

func newLineIterClosure(L *LState, file *lFile, toclose bool) *LFunction {
	ud := L.NewUserData()
	ud.Value = &lineIterState{file: file, toclose: toclose}
	return L.NewClosure(linesIter, ud)
}

func readLinesIterAux(L *LState, file *lFile, toclose bool) int {
	if file == nil || file.closed {
		L.RaiseError("file is already closed")
		return 0
	}
	if file.reader == nil {
		L.RaiseError("%s is opened for only writing.", file.Name())
		return 0
	}
	if err := file.flushWriteBuffer(); err != nil {
		if toclose {
			_, _ = closeFileResources(file)
		}
		L.RaiseError("%s", err.Error())
		return 0
	}
	line, err, iseof := readLineString(file.reader)
	if iseof {
		if toclose {
			if _, cerr := closeFileResources(file); cerr != nil {
				L.RaiseError("%s", cerr.Error())
				return 0
			}
		}
		L.Push(LNil)
		return 1
	}
	if err != nil {
		if toclose {
			_, _ = closeFileResources(file)
		}
		L.RaiseError("%s", err.Error())
		return 0
	}
	L.reg.PushV(valString(line))
	return 1
}

func linesIter(L *LState) int {
	var st *lineIterState
	if L.currentFrame != nil && L.currentFrame.Fn != nil {
		if uvs := L.currentFrame.Fn.Upvalues; len(uvs) > 0 && uvs[0] != nil {
			v := uvs[0].valueV()
			if v.isUserData() {
				st, _ = v.userData().Value.(*lineIterState)
			}
		}
	}
	if st == nil || st.file == nil {
		L.RaiseError("invalid line iterator state")
		return 0
	}
	return readLinesIterAux(L, st.file, st.toclose)
}

func fileLines(L *LState) int {
	file := checkFile(L)
	errorIfFileIsClosed(L, file)
	if file.reader == nil {
		L.RaiseError("%s is opened for only writing.", file.Name())
		return 0
	}
	L.Push(newLineIterClosure(L, file, false))
	return 1
}

func fileRead(L *LState) int {
	return fileReadAux(L, checkFile(L), 2)
}

var filebufOptions = []string{"no", "full", "line"}

func fileSetVBuf(L *LState) int {
	file := checkFile(L)
	errorIfFileIsClosed(L, file)
	if n := fileIsWritable(L, file); n != 0 {
		return n
	}
	mode := filebufOptions[L.CheckOption(2, filebufOptions)]

	bufsize := fileDefaultWriteBuffer
	if mode != "no" && L.GetTop() >= 3 && !L.getV(3).isNil() {
		v := L.getV(3)
		if !v.isNumber() {
			L.TypeError(3, LTNumber)
		}
		fv := float64(v.number())
		if math.IsNaN(fv) || math.IsInf(fv, 0) || fv < 0 || fv > float64(fileMaxWriteBuffer) || math.Trunc(fv) != fv {
			L.ArgError(3, fmt.Sprintf("invalid buffer size (must be an integer between 0 and %d)", fileMaxWriteBuffer))
		}
		n := int(fv)
		if n > 0 {
			bufsize = n
		}
	}

	if err := file.flushWriteBuffer(); err != nil {
		L.Push(LNil)
		L.Push(LString(err.Error()))
		return 2
	}

	sink := file.rawWriter
	if sink == nil {
		L.Push(LNil)
		L.Push(LString("file is not writable"))
		return 2
	}
	switch mode {
	case "no":
		file.writer = sink
	case "full":
		file.writer = bufio.NewWriterSize(sink, bufsize)
	case "line":
		file.writer = newLineBufferedWriter(sink, bufsize)
	}
	L.Push(LTrue)
	return 1
}

func ioInput(L *LState) int {
	if L.GetTop() == 0 {
		L.Push(getDefaultFileUD(L, fileDefInIndex))
		return 1
	}
	switch lv := L.Get(1).(type) {
	case LString:
		tbl := getDefaultFileTable(L)
		file, err := newFile(L, nil, string(lv), os.O_RDONLY, 0600, false, true)
		if err != nil {
			L.RaiseError("%s", err.Error())
		}
		tbl.rawSetIntV(fileDefInIndex, valUserData(file))
		L.Push(file)
		return 1
	case *LUserData:
		if f, ok := lv.Value.(*lFile); ok && f != nil {
			setDefaultFile(L, fileDefInIndex, lv)
			L.Push(lv)
			return 1
		}

	}
	L.ArgError(1, "string or file expedted, but got "+L.Get(1).Type().String())
	return 0
}

func ioClose(L *LState) int {
	if L.GetTop() == 0 {
		return fileCloseAux(L, getDefaultFile(L, fileDefOutIndex))
	}
	return fileClose(L)
}

func ioFlush(L *LState) int {
	return fileFlushAux(L, getDefaultFile(L, fileDefOutIndex))
}

func ioLines(L *LState) int {
	if L.GetTop() == 0 {
		ud := getDefaultFileUD(L, fileDefInIndex)
		file := ud.Value.(*lFile)
		if file.closed {
			L.RaiseError("default input file is closed")
			return 0
		}
		if file.reader == nil {
			L.RaiseError("%s is opened for only writing.", file.Name())
			return 0
		}
		L.Push(newLineIterClosure(L, file, false))
		L.Push(ud)
		return 2
	}

	path := L.CheckString(1)
	ud, err := newFile(L, nil, path, os.O_RDONLY, os.FileMode(0600), false, true)
	if err != nil {
		L.RaiseError("%s", err.Error())
		return 0
	}
	L.Push(newLineIterClosure(L, ud.Value.(*lFile), true))
	return 1
}

var ioOpenOpions = []string{"r", "rb", "w", "wb", "a", "ab", "r+", "rb+", "w+", "wb+", "a+", "ab+"}

func ioOpenFile(L *LState) int {
	path := L.CheckString(1)
	if L.GetTop() == 1 {
		L.Push(LString("r"))
	}
	mode := os.O_RDONLY
	perm := 0600
	writable := true
	readable := true
	switch ioOpenOpions[L.CheckOption(2, ioOpenOpions)] {
	case "r", "rb":
		mode = os.O_RDONLY
		writable = false
	case "w", "wb":
		mode = os.O_WRONLY | os.O_TRUNC | os.O_CREATE
		readable = false
	case "a", "ab":
		mode = os.O_WRONLY | os.O_APPEND | os.O_CREATE
	case "r+", "rb+":
		mode = os.O_RDWR
	case "w+", "wb+":
		mode = os.O_RDWR | os.O_TRUNC | os.O_CREATE
	case "a+", "ab+":
		mode = os.O_APPEND | os.O_RDWR | os.O_CREATE
	}
	file, err := newFile(L, nil, path, mode, os.FileMode(perm), writable, readable)
	if err != nil {
		L.Push(LNil)
		L.Push(LString(err.Error()))
		L.Push(LNumber(1)) // C-Lua compatibility: Original Lua pushes errno to the stack
		return 3
	}
	L.Push(file)
	return 1

}

var ioPopenOptions = []string{"r", "w"}

func ioPopen(L *LState) int {
	cmd := L.CheckString(1)
	if L.GetTop() == 1 {
		L.Push(LString("r"))
	} else if L.GetTop() > 1 && (L.Get(2)).Type() == LTNil {
		L.SetTop(1)
		L.Push(LString("r"))
	}
	var file *LUserData
	var err error

	switch ioPopenOptions[L.CheckOption(2, ioPopenOptions)] {
	case "r":
		file, err = newProcess(L, cmd, false, true)
	case "w":
		file, err = newProcess(L, cmd, true, false)
	}
	if err != nil {
		L.Push(LNil)
		L.Push(LString(err.Error()))
		return 2
	}
	L.Push(file)
	return 1
}

func ioRead(L *LState) int {
	return fileReadAux(L, getDefaultFile(L, fileDefInIndex), 1)
}

func ioType(L *LState) int {
	ud, udok := L.Get(1).(*LUserData)
	if !udok {
		L.Push(LNil)
		return 1
	}
	file, ok := ud.Value.(*lFile)
	if !ok || file == nil {
		L.Push(LNil)
		return 1
	}
	if file.closed {
		L.Push(LString("closed file"))
		return 1
	}
	L.Push(LString("file"))
	return 1
}

func ioTmpFile(L *LState) int {
	if L.G == nil || L.G.MainThread == nil || L.G.MainThread.IsClosed() {
		L.Push(LNil)
		L.Push(LString("cannot create temporary file on closed state"))
		return 2
	}
	file, err := os.CreateTemp("", "")
	if err != nil {
		L.Push(LNil)
		L.Push(LString(err.Error()))
		return 2
	}
	ud, _ := newFile(L, file, "", 0, os.FileMode(0), true, true)
	lf := ud.Value.(*lFile)
	lf.tempPath = file.Name()
	L.G.tempFiles = append(L.G.tempFiles, lf)
	L.Push(ud)
	return 1
}

func ioOutput(L *LState) int {
	if L.GetTop() == 0 {
		L.Push(getDefaultFileUD(L, fileDefOutIndex))
		return 1
	}
	switch lv := L.Get(1).(type) {
	case LString:
		tbl := getDefaultFileTable(L)
		file, err := newFile(L, nil, string(lv), os.O_WRONLY|os.O_CREATE, 0600, true, false)
		if err != nil {
			L.RaiseError("%s", err.Error())
		}
		tbl.rawSetIntV(fileDefOutIndex, valUserData(file))
		L.Push(file)
		return 1
	case *LUserData:
		if f, ok := lv.Value.(*lFile); ok && f != nil {
			setDefaultFile(L, fileDefOutIndex, lv)
			L.Push(lv)
			return 1
		}

	}
	L.ArgError(1, "string or file expedted, but got "+L.Get(1).Type().String())
	return 0
}

func ioWrite(L *LState) int {
	return fileWriteAux(L, getDefaultFile(L, fileDefOutIndex), 1)
}

//
