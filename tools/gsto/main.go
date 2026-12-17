package main

import (
	"bufio"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/argon2"
	"golang.org/x/sys/windows"
	"golang.org/x/term"
)

const (
	appName     = "gsto"
	appVersion  = "v1.26.0"
	repoFolder  = ".gsto"
	blobFolder  = "blob"
	blockSuffix = ".ge"
	bookSuffix  = ".gs"
	fekLen      = 32
	saltLen     = 16
	nonceLen    = 12 // 密码本，blob都用这个配置
	gcmTagSize  = 16
	blockSize   = 1 << 20 // 1 MiB

)

var (
	workDir          string
	repoDir          string
	blobDir          string
	bookPath         string
	mainPwd          []byte
	mainBook         PasswordBook
	defaultBookName  = "book" + bookSuffix
	lineReader       = bufio.NewReader(os.Stdin)
	bufPool          = sync.Pool{New: func() any { return make([]byte, blockSize) }}
	taskChan         chan *Task
	taskWG           sync.WaitGroup
	taskProgress     *TaskProgress
	workerPoolSize   int
	wipeFreeTempName = ".gsto_wipe_free_tmp"
	skipSystemNames  = map[string]bool{
		// windows
		"$recycle.bin":              true,
		"system volume information": true,
		"recovery":                  true,
		"config.msi":                true,
		"pagefile.sys":              true,
		"hiberfil.sys":              true,
		"swapfile.sys":              true,
		// linux
		"lost+found": true,
		// macos
		".ds_store": true,
		".trashes":  true,
	}
)

type TaskType int

const (
	TaskEncrypt TaskType = iota
	TaskDecrypt
	TaskDelete
	TaskCopyBlob
)

type Task struct {
	typ       TaskType
	relPath   string
	oldBlobID string
	entry     *BookEntry
	srcBlob   string
	dstBlob   string
	Result    *TaskResult
	progress  *TaskProgress
}

type TaskResult struct {
	typ      TaskType
	relPath  string
	blobID   string
	ok       bool
	err      error
	newEntry *BookEntry
}

type SyncResult struct {
	addList    []string
	updateList []string
	failList   []string
	toRemove   []string
	skipped    int
}

type FileMeta struct {
	MTime time.Time `json:"mtime"`
	CTime time.Time `json:"ctime,omitzero"`
}

type BookEntry struct {
	BlobID  string    `json:"-"`
	RelPath string    `json:"relpath"`
	FEK     []byte    `json:"fek"`
	Meta    *FileMeta `json:"meta,omitempty"`
}

type PasswordBook map[string]BookEntry

func getDiskFree(dir string) (freeBytes uint64, totalBytes uint64, err error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return 0, 0, err
	}
	vol := filepath.VolumeName(abs)
	var free, total uint64
	err = windows.GetDiskFreeSpaceEx(windows.StringToUTF16Ptr(vol), &free, &total, nil)
	return free, total, err
}

func wipeFree(targetDir string) error {
	free, total, err := getDiskFree(targetDir)
	if err != nil {
		return fmt.Errorf("获取磁盘信息失败: %w", err)
	}
	vol := filepath.VolumeName(targetDir)

	fmt.Printf("\n目标卷：%s\n空闲：%.2f GB / 总容量 %.2f GB\n",
		vol, float64(free)/1024/1024/1024, float64(total)/1024/1024/1024)
	fmt.Println("\n警告：填充空闲空间，磁盘会临时占满；\nSSD 仅覆盖文件系统可见 LBA，不是安全擦除。\n")
	confirmAnswer, err := readPrompt("确认擦除？(y/n)：")
	if err != nil || strings.ToLower(confirmAnswer) != "y" {
		fmt.Println("操作已取消")
		return nil
	}

	tmpPath := filepath.Join(vol, wipeFreeTempName)
	f, err := os.Create(tmpPath)
	if err != nil {
		return fmt.Errorf("创建临时填充文件失败: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	clean := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		fmt.Println("\n临时文件已自动清理")
	}
	defer clean()

	const blockSize = 1 << 24 //16 MiB
	buf := make([]byte, blockSize)
	var written uint64

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("用户中断")
		default:
		}

		n, err := f.Write(buf)
		if err != nil {
			var sysErr syscall.Errno
			if errors.As(err, &sysErr) && sysErr == windows.ERROR_DISK_FULL {
				_ = f.Sync()
				fmt.Printf("\r填充完成，共写入 %.2f GB，100.00%%\n", float64(written)/1024/1024/1024)
				return nil
			}
			return err
		}
		written += uint64(n)

		pct := float64(written) / float64(free) * 100
		if pct > 100 {
			pct = 100
		}
		fmt.Printf("\r进度：%.2f %%  已写：%.2f GB", pct, float64(written)/1024/1024/1024)
	}
}

func getSystemVolume() (string, error) {
	sysRoot := os.Getenv("SystemRoot")
	if sysRoot == "" {
		return "", errors.New("无法读取 SystemRoot 环境变量")
	}
	vol := filepath.VolumeName(sysRoot)
	return vol, nil
}

func doWipeFree(driveArg string) {
	vol := filepath.VolumeName(driveArg)
	if vol == "" {
		fmt.Fprintf(os.Stderr, "错误：%q 不是合法盘符\n", driveArg)
		return
	}

	// 获取系统卷
	sysVol, errSys := getSystemVolume()
	if errSys != nil {
		fmt.Fprintf(os.Stderr, "获取系统分区失败: %v\n", errSys)
		return
	}

	// 禁止擦系统分区，不区分大小写
	if strings.EqualFold(vol, sysVol) {
		fmt.Fprintf(os.Stderr, "错误：禁止擦除系统分区 %s\n", vol)
		return
	}

	// 校验盘符可访问
	f, err := os.Open(vol)
	if err != nil {
		fmt.Fprintf(os.Stderr, "无法访问分区 %s : %v\n", vol, err)
		return
	}
	_ = f.Close()

	start := time.Now()
	if err := wipeFree(vol); err != nil {
		fmt.Fprintln(os.Stderr, "擦空闲失败：", err)
	}
	fmt.Printf("耗时：%v\n", time.Since(start))
}

func wipeBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func destroyBook(b PasswordBook) {
	for blobID, entry := range b {
		wipeBytes(entry.FEK)
		delete(b, blobID)
	}
}

func destroyMainBook() {
	destroyBook(mainBook)
	mainBook = nil
}

func blobIDToBlobPath(baseDir, blobID string) string {
	prefix := "00"
	if len(blobID) >= 2 {
		prefix = blobID[:2]
	}
	return filepath.Join(baseDir, prefix, blobID+blockSuffix)
}

func ensureBlobDirByID(baseDir, blobID string) error {
	return os.MkdirAll(filepath.Dir(blobIDToBlobPath(baseDir, blobID)), 0755)
}

func repoPaths(base string) (abs, book, blob string) {
	dir := filepath.Join(base, repoFolder)
	abs, _ = filepath.Abs(dir)
	book = filepath.Join(dir, defaultBookName)
	blob = filepath.Join(dir, blobFolder)
	return
}

func findBookFile(repoDir string) (list []string, err error) {
	ents, err := os.ReadDir(repoDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		if e.Name() == defaultBookName {
			return []string{filepath.Join(repoDir, e.Name())}, nil
		}
		if filepath.Ext(e.Name()) == bookSuffix {
			list = append(list, filepath.Join(repoDir, e.Name()))
		}
	}
	return list, nil
}

func selectBookFile(repoDir string) (string, error) {
	list, err := findBookFile(repoDir)
	if err != nil {
		return "", err
	}
	switch len(list) {
	case 0:
		return "", nil
	case 1:
		return list[0], nil
	default:
		fmt.Printf("\n仓库内找到多个 %s 密码本：\n", bookSuffix)
		for i, filePath := range list {
			fmt.Printf("%d. %s\n", i+1, filePath)
		}
		inp, err := readPrompt("\n请输入序号选择：")
		if err != nil {
			return "", err
		}
		if inp == "" {
			return "", errors.New("未选择！")
		}
		sel, err := strconv.Atoi(inp)
		if err != nil || sel < 1 || sel > len(list) {
			return "", errors.New("无效序号！")
		}
		return list[sel-1], nil
	}
}

func hasAnyBook(repoDir string) (bool, error) {
	list, err := findBookFile(repoDir)
	if err != nil {
		return false, err
	}
	return len(list) > 0, nil
}

func detectWorkDir(baseDir string) error {
	absPath, err := filepath.Abs(baseDir)
	if err != nil {
		return err
	}
	if err := os.Chdir(absPath); err != nil {
		return fmt.Errorf("切换工作目录失败: %w", err)
	}
	workDir = absPath
	repoDir, _, blobDir = repoPaths(absPath)
	return nil
}

func getFileMeta(path string) (*FileMeta, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	meta := &FileMeta{MTime: info.ModTime()}
	if stat, ok := info.Sys().(*windows.Win32FileAttributeData); ok {
		meta.CTime = time.Unix(0, stat.CreationTime.Nanoseconds())
	}
	return meta, nil
}

func setFileMeta(path string, meta *FileMeta) {
	if meta == nil {
		return
	}
	_ = os.Chtimes(path, meta.MTime, meta.MTime)
	if meta.CTime.IsZero() {
		return
	}
	h, err := windows.CreateFile(
		windows.StringToUTF16Ptr(path),
		windows.FILE_WRITE_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		fmt.Printf("warn: 无法恢复创建时间 %s: %v\n", path, err)
		return
	}
	defer windows.CloseHandle(h)
	ft := windows.NsecToFiletime(meta.CTime.UnixNano())
	_ = windows.SetFileTime(h, &ft, nil, nil)
}

func mustUnderWorkDirAndNotInRepo(absFile string) (string, error) {
	fAbs, err := filepath.Abs(absFile)
	if err != nil {
		return "", err
	}
	fileSlash := filepath.ToSlash(fAbs)
	rootSlash := filepath.ToSlash(workDir)
	repoSlash := filepath.ToSlash(repoDir)
	if fileSlash != rootSlash && !strings.HasPrefix(fileSlash, rootSlash+"/") {
		return "", errors.New("文件不在仓库目录下，禁止添加")
	}
	if fileSlash == repoSlash || strings.HasPrefix(fileSlash, repoSlash+"/") {
		return "", fmt.Errorf("%s 内部文件不允许加密", repoFolder)
	}
	rel, err := filepath.Rel(workDir, fAbs)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

func safeJoin(root, rel string) (string, error) {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	target := filepath.Join(rootAbs, rel)
	targetClean := filepath.Clean(target)
	rootSlash := filepath.ToSlash(rootAbs)
	targetSlash := filepath.ToSlash(targetClean)
	if !strings.HasPrefix(targetSlash, rootSlash+"/") && targetSlash != rootSlash {
		return "", errors.New("路径逃逸")
	}
	return targetClean, nil
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func readNumber(s string, start int) (uint64, int) {
	var value uint64
	index := start
	for index < len(s) && isDigit(s[index]) {
		value = value*10 + uint64(s[index]-'0')
		index++
	}
	return value, index
}

func naturalLess(a, b string) bool {
	var i, j int
	for i < len(a) && j < len(b) {
		da := isDigit(a[i])
		db := isDigit(b[j])
		if da && db {
			numA, endA := readNumber(a, i)
			numB, endB := readNumber(b, j)
			if numA != numB {
				return numA < numB
			}
			i, j = endA, endB
			continue
		}
		if a[i] != b[j] {
			return a[i] < b[j]
		}
		i++
		j++
	}
	return i < len(a)
}

func matchAnyPattern(name string, patterns []string) (bool, error) {
	for _, pat := range patterns {
		m, err := filepath.Match(pat, name)
		if err != nil {
			return false, fmt.Errorf("pattern %q 语法错误: %w", pat, err)
		}
		if m {
			return true, nil
		}
	}
	return false, nil
}

func matchBookMultiPattern(book PasswordBook, patterns []string) ([]*BookEntry, error) {
	start := time.Now()
	pathSet := make(map[string]struct{})
	for _, entry := range book {
		ok, err := matchAnyPattern(entry.RelPath, patterns)
		if err != nil {
			return nil, err
		}
		if ok {
			pathSet[entry.BlobID] = struct{}{}
		}
	}
	res := make([]*BookEntry, 0, len(pathSet))
	for blobID := range pathSet {
		entry := book[blobID]
		res = append(res, &entry)
	}
	sort.Slice(res, func(p, q int) bool {
		return naturalLess(res[p].RelPath, res[q].RelPath)
	})
	fmt.Printf("匹配完成，耗时：%v，匹配数量：%d\n", time.Since(start), len(res))
	return res, nil
}

func scanLocalGlob(patterns []string) ([]string, error) {
	start := time.Now()
	pathSet := make(map[string]struct{})
	err := filepath.Walk(workDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if skipSystemNames[strings.ToLower(filepath.Base(p))] {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if info.IsDir() {
			if filepath.Base(p) == repoFolder {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(workDir, p)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		m, err := matchAnyPattern(relSlash, patterns)
		if err != nil {
			return err
		}
		if m {
			pathSet[relSlash] = struct{}{}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	list := make([]string, 0, len(pathSet))
	for k := range pathSet {
		list = append(list, k)
	}
	sort.Slice(list, func(i, j int) bool {
		return naturalLess(list[i], list[j])
	})
	fmt.Printf("扫描完成，耗时：%v，匹配数量：%d\n", time.Since(start), len(list))
	return list, nil
}

func printEntryMatchList(list []*BookEntry) {
	fmt.Println("\n匹配列表：")
	for i, entry := range list {
		fmt.Printf("[%d] %s\n", i+1, entry.RelPath)
	}
}

func parseSelection(input string, maxN int) ([]int, error) {
	input = strings.ToLower(input)
	if input == "all" || input == "a" {
		all := make([]int, 0, maxN)
		for i := 1; i <= maxN; i++ {
			all = append(all, i)
		}
		return all, nil
	}
	var out []int
	for segment := range strings.SplitSeq(input, ";") {
		segment = strings.TrimSpace(segment)
		if segment == "" {
			continue
		}
		if strings.Contains(segment, "-") {
			rr := strings.SplitN(segment, "-", 2)
			s, err := strconv.Atoi(strings.TrimSpace(rr[0]))
			if err != nil {
				return nil, fmt.Errorf("无效范围 %q", segment)
			}
			e, err := strconv.Atoi(strings.TrimSpace(rr[1]))
			if err != nil {
				return nil, fmt.Errorf("无效范围 %q", segment)
			}
			if s > e {
				s, e = e, s
			}
			for i := s; i <= e; i++ {
				if i >= 1 && i <= maxN {
					out = append(out, i)
				}
			}
		} else {
			n, err := strconv.Atoi(strings.TrimSpace(segment))
			if err != nil || n < 1 || n > maxN {
				return nil, fmt.Errorf("无效序号 %q", segment)
			}
			out = append(out, n)
		}
	}
	return out, nil
}

func deriveBookKey(password, salt []byte) []byte {
	return argon2.IDKey(password, salt, 3, 256*1024, 4, 32)
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

func encryptBook(book PasswordBook, password []byte, outPath string) error {
	raw, err := json.Marshal(book)
	if err != nil {
		return err
	}
	salt := randBytes(saltLen)
	key := deriveBookKey(password, salt)
	blk, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return err
	}
	nonce := randBytes(nonceLen)
	enc := gcm.Seal(nil, nonce, raw, nil)
	f, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(salt); err != nil {
		return err
	}
	if _, err := f.Write(nonce); err != nil {
		return err
	}
	_, err = f.Write(enc)
	return err
}

func decryptBook(password []byte, inPath string) (PasswordBook, error) {
	f, err := os.Open(inPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	head := make([]byte, saltLen+nonceLen)
	if _, err := io.ReadFull(f, head); err != nil {
		return nil, errors.New("密码本文件无效")
	}
	salt := head[:saltLen]
	nonce := head[saltLen:]
	body, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	key := deriveBookKey(password, salt)
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, nonce, body, nil)
	if err != nil {
		return nil, errors.New("密码错误或密码本损坏")
	}
	var book PasswordBook
	if err := json.Unmarshal(plain, &book); err != nil {
		return nil, err
	}
	for blobID, entry := range book {
		entry.BlobID = blobID
		book[blobID] = entry
	}
	return book, nil
}

func initRepo(base string, pwd []byte) (PasswordBook, error) {
	newRepoAbs, _, newBlobDir := repoPaths(base)
	if err := os.MkdirAll(newRepoAbs, 0755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(newBlobDir, 0755); err != nil {
		return nil, err
	}
	bk := make(PasswordBook)
	targetBook := filepath.Join(newRepoAbs, defaultBookName)
	if err := encryptBook(bk, pwd, targetBook); err != nil {
		return nil, err
	}
	return bk, nil
}

func saveMainBook() error {
	return encryptBook(mainBook, mainPwd, bookPath)
}

func readPrompt(prompt string) (string, error) {
	fmt.Print(prompt)
	line, err := lineReader.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func readPassword(prompt string) ([]byte, error) {
	fmt.Print(prompt)
	fd := int(os.Stdin.Fd())
	b, err := term.ReadPassword(fd)
	fmt.Println()
	return b, err
}

func readNewPassword() ([]byte, error) {
	p1, err := readPassword("设置密码：")
	if err != nil {
		return nil, err
	}
	if len(p1) == 0 {
		return nil, errors.New("密码不能为空！")
	}
	p2, err := readPassword("确认密码：")
	if err != nil {
		return nil, err
	}
	if string(p1) == string(p2) {
		return p1, nil
	}
	return nil, errors.New("两次输入密码不一致！")
}

func unlockRepoAt(repoRoot string) (PasswordBook, []byte, string, error) {
	repoAbs, _, _ := repoPaths(repoRoot)
	selected, err := selectBookFile(repoAbs)
	if err != nil || selected == "" {
		return nil, nil, "", err
	}
	fmt.Printf("密码本：%s\n", selected)
	p, err := readPassword("请输入密码：")
	if err != nil {
		return nil, nil, "", err
	}
	b, err := decryptBook(p, selected)
	if err != nil {
		return nil, nil, "", err
	}
	return b, p, selected, nil
}

func findEntryByRelPath(book PasswordBook, relPath string) *BookEntry {
	for _, entry := range book {
		if entry.RelPath == relPath {
			copyEntry := entry
			return &copyEntry
		}
	}
	return nil
}

// encryptStream 流式AES‑GCM加密
// 协议格式：
//
//	[blockSize]，标记明文分块大小
//	循环每个数据块:
//	   [noncePerBlk] nonce:前8字节计数器counter，后4字节填充0
//	   [ct] gcm.Seal输出：密文 + 末尾16字节GCM tag
//
// fek: 文件独立的32字节AES密钥
// in: 明文输入流；out: 加密blob输出流
func encryptStream(in io.Reader, out io.Writer, fek []byte) error {
	blkCipher, err := aes.NewCipher(fek)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(blkCipher)
	if err != nil {
		return err
	}

	// 写入头部：4字节大端，记录本文件明文分块大小
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(blockSize))
	if _, err := out.Write(hdr[:]); err != nil {
		return err
	}

	var counter uint64                 // 块计数器，每个文件从0开始单调递增
	nonceBuf := make([]byte, nonceLen) // nonce缓冲区 12字节，make默认全部置0，后4字节天然为0

	// 从缓冲池获取明文缓冲区，整个加密复用同一块；defer保证任意退出路径归还
	buf := bufPool.Get().([]byte)
	defer func() {
		// 擦除明文
		for i := range buf {
			buf[i] = 0
		}
		bufPool.Put(buf)
	}()

	for {
		// 读取明文，最多读取 blockSize
		n, err := in.Read(buf)

		if n > 0 {
			// nonce：写入块计数器counter，后4字节保持0
			binary.BigEndian.PutUint64(nonceBuf[0:8], counter)

			// gcm.Seal 返回 = 密文 + 末尾16字节GCM tag，ct为函数内部新分配切片，不从bufPool取
			ct := gcm.Seal(nil, nonceBuf, buf[:n], nil)

			// 先写入12字节nonce，再写入密文+tag
			if _, werr := out.Write(nonceBuf); werr != nil {
				return werr
			}
			if _, werr := out.Write(ct); werr != nil {
				return werr
			}
			counter++ // 计数器递增
		}

		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// decryptStream 流式AES‑GCM解密，与encryptStream配对
// in: blob加密流输入；out: 明文输出流
// fek: 文件独立的32字节AES密钥
func decryptStream(in io.Reader, out io.Writer, fek []byte) error {
	blkCipher, err := aes.NewCipher(fek)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(blkCipher)
	if err != nil {
		return err
	}

	// 读取4字节头部blockSize，分块大小
	var hdr [4]byte
	if _, err := io.ReadFull(in, hdr[:]); err != nil {
		return errors.New("读取加密头失败")
	}
	readBlockSize := binary.BigEndian.Uint32(hdr[:])
	if readBlockSize != uint32(blockSize) {
		return errors.New("块大小不匹配，文件版本不同或损坏")
	}

	for {
		// 读取完整nonce，每个块前置存储nonce
		nonce := make([]byte, nonceLen)
		if _, err := io.ReadFull(in, nonce); err != nil {
			if err == io.EOF {
				break
			}
			return err
		}

		// ctBuf: 接收密文+末尾16字节tag
		ctBuf := make([]byte, blockSize+gcmTagSize)
		n, err := in.Read(ctBuf)
		if err != nil && err != io.EOF {
			return err
		}
		if n == 0 {
			break
		}

		// gcm.Open: 输入完整【密文+tag】切片，内部自动拆分tag校验
		plain, err := gcm.Open(nil, nonce, ctBuf[:n], nil)
		if err != nil {
			return errors.New("块校验失败，文件损坏或密钥错误")
		}

		if _, err := out.Write(plain); err != nil {
			return err
		}
	}
	return nil
}

func encryptSingleFileStream(relSlash string, oldBlobID string) (BookEntry, error) {
	absPath := filepath.Join(workDir, filepath.FromSlash(relSlash))
	statInfo, err := os.Stat(absPath)
	if err != nil {
		return BookEntry{}, fmt.Errorf("SKIP:%w", err)
	}
	if statInfo.IsDir() {
		return BookEntry{}, fmt.Errorf("SKIP:不是文件")
	}
	rel, err := mustUnderWorkDirAndNotInRepo(absPath)
	if err != nil {
		return BookEntry{}, fmt.Errorf("SKIP:%w", err)
	}
	meta, err := getFileMeta(absPath)
	if err != nil {
		return BookEntry{}, fmt.Errorf("SKIP:%w", err)
	}
	var blobID string
	if oldBlobID != "" {
		blobID = oldBlobID
	} else {
		u := uuid.New()
		blobID = hex.EncodeToString(u[:])
	}
	fek := randBytes(fekLen)
	outFull := blobIDToBlobPath(blobDir, blobID)
	if err := ensureBlobDirByID(blobDir, blobID); err != nil {
		return BookEntry{}, err
	}
	inF, err := os.Open(absPath)
	if err != nil {
		return BookEntry{}, err
	}
	defer inF.Close()
	outF, err := os.Create(outFull)
	if err != nil {
		return BookEntry{}, err
	}
	defer outF.Close()
	if err := encryptStream(inF, outF, fek); err != nil {
		return BookEntry{}, err
	}
	return BookEntry{
		RelPath: rel,
		BlobID:  blobID,
		FEK:     fek,
		Meta:    meta,
	}, nil
}

func decryptSingleFileStream(outRoot, rel string, entry BookEntry) error {
	encPath := blobIDToBlobPath(blobDir, entry.BlobID)
	encF, err := os.Open(encPath)
	if err != nil {
		return err
	}
	defer encF.Close()
	targetFile, err := safeJoin(outRoot, rel)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(targetFile), 0755); err != nil {
		return err
	}
	outF, err := os.Create(targetFile)
	if err != nil {
		return err
	}
	defer outF.Close()
	if err := decryptStream(encF, outF, entry.FEK); err != nil {
		return err
	}
	setFileMeta(targetFile, entry.Meta)
	return nil
}

func copyBlob(srcBlob, dstBlob string) error {
	in, err := os.Open(srcBlob)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dstBlob)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

func doTask(task *Task) {
	defer taskWG.Done()
	taskResult := TaskResult{
		typ:     task.typ,
		relPath: task.relPath,
		blobID:  task.oldBlobID,
	}
	switch task.typ {
	case TaskEncrypt:
		entry, err := encryptSingleFileStream(task.relPath, task.oldBlobID)
		if err != nil {
			taskResult.ok = false
			taskResult.err = err
		} else {
			taskResult.ok = true
			taskResult.newEntry = &entry
		}
	case TaskDecrypt:
		if err := decryptSingleFileStream(workDir, task.relPath, *task.entry); err != nil {
			taskResult.ok = false
			taskResult.err = err
		} else {
			taskResult.ok = true
		}
	case TaskDelete:
		if err := os.Remove(blobIDToBlobPath(blobDir, task.entry.BlobID)); err != nil {
			taskResult.ok = false
			taskResult.err = err
		} else {
			taskResult.ok = true
			taskResult.blobID = task.entry.BlobID
		}
	case TaskCopyBlob:
		if err := copyBlob(task.srcBlob, task.dstBlob); err != nil {
			taskResult.ok = false
			taskResult.err = err
		} else {
			taskResult.ok = true
		}
	}
	task.Result = &taskResult
	if task.progress != nil {
		task.progress.OneDone()
	}
}

func workerLoop() {
	for t := range taskChan {
		doTask(t)
	}
}

type TaskProgress struct {
	total    int
	doneCnt  atomic.Uint64
	stopChan chan struct{}
	closed   atomic.Bool
}

func (t *TaskProgress) Reset(total int) {
	t.total = total
	t.doneCnt.Store(0)
	t.stopChan = make(chan struct{})
	t.closed.Store(false)
}

func (t *TaskProgress) Run() {
	if t.total <= 1 {
		return
	}
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-t.stopChan:
				return
			case <-ticker.C:
				if t.closed.Load() {
					return
				}
				d := t.doneCnt.Load()
				pct := float64(d) / float64(t.total) * 100
				fmt.Printf("\r[进度] %d/%d  (%.1f%%)   ", d, t.total, pct)
			}
		}
	}()
}

func (t *TaskProgress) OneDone() {
	t.doneCnt.Add(1)
}

func (t *TaskProgress) Close() {
	if t.total <= 1 {
		return
	}
	t.closed.Store(true)
	fmt.Printf("\r[进度] %d/%d  (100.0%%)   ", t.total, t.total)
	close(t.stopChan)
	fmt.Println()
}

func submitTasks(tasks []*Task) []*TaskResult {
	total := len(tasks)
	if total == 0 {
		return nil
	}
	taskProgress.Reset(len(tasks))
	taskProgress.Run()
	for _, t := range tasks {
		taskWG.Add(1)
		taskChan <- t
	}
	taskWG.Wait()
	taskProgress.Close()
	results := make([]*TaskResult, 0, total)
	for _, t := range tasks {
		if t.Result != nil {
			results = append(results, t.Result)
		}
	}
	return results
}

type syncWorkItem struct {
	rel    string
	srcEnt BookEntry
}

func syncBookToOther(srcBook, dstBook PasswordBook, srcBlobDir, dstBlobDir string) SyncResult {
	var syncWorkItemList []syncWorkItem
	var tasks []*Task
	for _, srcEntry := range srcBook {
		dstEntry := findEntryByRelPath(dstBook, srcEntry.RelPath)
		if dstEntry != nil && dstEntry.Meta != nil && srcEntry.Meta != nil &&
			dstEntry.Meta.MTime.Equal(srcEntry.Meta.MTime) {
			continue
		}
		_ = ensureBlobDirByID(dstBlobDir, srcEntry.BlobID)
		syncWorkItemList = append(syncWorkItemList, syncWorkItem{rel: srcEntry.RelPath, srcEnt: srcEntry})
		tasks = append(tasks, &Task{
			typ:      TaskCopyBlob,
			srcBlob:  blobIDToBlobPath(srcBlobDir, srcEntry.BlobID),
			dstBlob:  blobIDToBlobPath(dstBlobDir, srcEntry.BlobID),
			progress: taskProgress,
		})
	}
	fmt.Printf("正在执行 %d 个同步任务，请勿关闭...\n", len(tasks))
	results := submitTasks(tasks)
	var addList, updateList, failList []string
	for idx, taskResultItem := range results {
		workItem := syncWorkItemList[idx]
		if !taskResultItem.ok {
			failList = append(failList, fmt.Sprintf("[失败] %s：%v", workItem.rel, taskResultItem.err))
			continue
		}
		if dstEntry := findEntryByRelPath(dstBook, workItem.rel); dstEntry != nil {
			if dstEntry.BlobID != workItem.srcEnt.BlobID {
				_ = os.Remove(blobIDToBlobPath(dstBlobDir, dstEntry.BlobID))
				delete(dstBook, dstEntry.BlobID)
			}
			dstBook[workItem.srcEnt.BlobID] = workItem.srcEnt
			updateList = append(updateList, fmt.Sprintf("[更新] %s ok", workItem.rel))
		} else {
			dstBook[workItem.srcEnt.BlobID] = workItem.srcEnt
			addList = append(addList, fmt.Sprintf("[新增] %s ok", workItem.rel))
		}
	}
	var toRemove []string
	for _, entry := range dstBook {
		if findEntryByRelPath(srcBook, entry.RelPath) == nil {
			toRemove = append(toRemove, entry.RelPath)
		}
	}
	if len(toRemove) > 0 {
		fmt.Printf("\n目标仓库存在 %d 条源仓库没有的记录：\n", len(toRemove))
		for _, rel := range toRemove {
			fmt.Println(" - " + rel)
		}
		confirmAnswer, err := readPrompt("是否删除这些条目？(y/n)：")
		if err == nil && strings.ToLower(confirmAnswer) == "y" {
			for _, rel := range toRemove {
				entry := findEntryByRelPath(dstBook, rel)
				if entry == nil {
					continue
				}
				_ = os.Remove(blobIDToBlobPath(dstBlobDir, entry.BlobID))
				delete(dstBook, entry.BlobID)
				fmt.Printf("[移除] %s\n", rel)
			}
		} else {
			fmt.Println("跳过删除远端多余条目！")
		}
	}
	return SyncResult{
		addList:    addList,
		updateList: updateList,
		failList:   failList,
		toRemove:   toRemove,
		skipped:    len(srcBook) - len(syncWorkItemList),
	}
}

type listItem struct {
	rel   string
	mtime string
}

func doList() {
	empty := len(mainBook) == 0
	if empty {
		fmt.Println("仓库暂无数据")
		return
	}
	patternInput, err := readPrompt("通配符过滤（*;doc/*;*.pdf）：")
	if err != nil {
		return
	}
	var patterns []string
	patternInput = strings.TrimSpace(patternInput)
	if patternInput != "" {
		patterns = splitPatterns(patternInput)
	}
	var list []listItem
	if len(patterns) == 0 {
		for _, entry := range mainBook {
			mTimeStr := "-"
			if entry.Meta != nil && !entry.Meta.MTime.IsZero() {
				mTimeStr = entry.Meta.MTime.Format(time.DateTime)
			}
			list = append(list, listItem{
				rel:   entry.RelPath,
				mtime: mTimeStr,
			})
		}
	} else {
		entryList, err := matchBookMultiPattern(mainBook, patterns)
		if err != nil {
			fmt.Printf("匹配错误：%v\n", err)
			return
		}
		for _, entry := range entryList {
			mTimeStr := "-"
			if entry.Meta != nil && !entry.Meta.MTime.IsZero() {
				mTimeStr = entry.Meta.MTime.Format(time.DateTime)
			}
			list = append(list, listItem{
				rel:   entry.RelPath,
				mtime: mTimeStr,
			})
		}
	}
	sort.Slice(list, func(i, j int) bool {
		return naturalLess(list[i].rel, list[j].rel)
	})
	fmt.Printf("\n==== 文件列表，共 %d 条记录 ====\n", len(list))
	for i, item := range list {
		fmt.Printf("[%d] [%s] %s\n", i+1, item.mtime, item.rel)
	}
	fmt.Println()
}

func doListDir() {
	if len(mainBook) == 0 {
		fmt.Println("仓库暂无数据")
		return
	}
	pathSet := make(map[string]struct{})
	for _, entry := range mainBook {
		dir := filepath.Dir(entry.RelPath)
		if dir == "." {
			continue
		}
		pathSet[dir] = struct{}{}
	}
	dirs := make([]string, 0, len(pathSet))
	for d := range pathSet {
		dirs = append(dirs, d)
	}
	sort.Slice(dirs, func(i, j int) bool {
		return naturalLess(dirs[i], dirs[j])
	})
	fmt.Printf("\n==== 目录列表，共 %d 个目录 ====\n", len(dirs))
	for i, d := range dirs {
		fmt.Printf("[%d] %s\n", i+1, d)
	}
}

func doEncrypt() {
	patternInput, err := readPrompt("通配符过滤（cs/*;*.txt）：")
	if err != nil || patternInput == "" {
		return
	}
	patterns := splitPatterns(patternInput)
	if len(patterns) == 0 {
		return
	}
	list, err := scanLocalGlob(patterns)
	if err != nil {
		fmt.Printf("扫描错误：%v\n", err)
		return
	}
	if len(list) == 0 {
		fmt.Println("没有匹配本地文件")
		return
	}
	var addCount, updateCount int
	fmt.Println("\n匹配列表：")
	for i, rel := range list {
		oldEntry := findEntryByRelPath(mainBook, rel)
		if oldEntry == nil {
			addCount++
			fmt.Printf("[%d][新增] %s\n", i+1, rel)
		} else {
			updateCount++
			fmt.Printf("[%d][更新] %s\n", i+1, rel)
		}
	}
	fmt.Printf("\n[匹配统计] 新增：%d 更新：%d\n\n", addCount, updateCount)
	selectionInput, err := readPrompt("选择序号（all / 1;3;5-7）：")
	if err != nil || selectionInput == "" {
		return
	}
	sel, err := parseSelection(selectionInput, len(list))
	if err != nil {
		fmt.Println(err)
		return
	}
	procStartTime := time.Now()
	tasks := make([]*Task, 0, len(sel))
	for _, idx := range sel {
		relSlash := list[idx-1]
		oldBlobID := ""
		if oldEntry := findEntryByRelPath(mainBook, relSlash); oldEntry != nil {
			oldBlobID = oldEntry.BlobID
		}
		tasks = append(tasks, &Task{
			typ:       TaskEncrypt,
			relPath:   relSlash,
			oldBlobID: oldBlobID,
			progress:  taskProgress,
		})
	}
	fmt.Printf("正在执行 %d 个加密任务，请勿关闭...\n", len(tasks))
	results := submitTasks(tasks)
	var addList, updateList, skipList, failList []string
	for _, taskResultItem := range results {
		if !taskResultItem.ok {
			errMsg := taskResultItem.err.Error()
			if after, ok := strings.CutPrefix(errMsg, "SKIP:"); ok {
				skipList = append(skipList, fmt.Sprintf("[跳过] %s：%s", taskResultItem.relPath, after))
			} else {
				failList = append(failList, fmt.Sprintf("[失败] %s：%v", taskResultItem.relPath, taskResultItem.err))
			}
			continue
		}
		newEntry := taskResultItem.newEntry
		oldEntry := findEntryByRelPath(mainBook, newEntry.RelPath)
		if oldEntry != nil && oldEntry.BlobID != newEntry.BlobID {
			origOldCacheEntry := mainBook[oldEntry.BlobID]
			wipeBytes(origOldCacheEntry.FEK)
			delete(mainBook, oldEntry.BlobID)
		}
		mainBook[newEntry.BlobID] = *newEntry
		if oldEntry != nil {
			updateList = append(updateList, fmt.Sprintf("[更新] %s ok", newEntry.RelPath))
		} else {
			addList = append(addList, fmt.Sprintf("[新增] %s ok", newEntry.RelPath))
		}
	}
	printResultGroups("加密明细", []resultGroup{
		{"新增", addList},
		{"更新", updateList},
		{"跳过", skipList},
		{"失败", failList},
	})
	if err := saveMainBook(); err != nil {
		fmt.Printf("\n保存仓库失败：%v\n", err)
		return
	}
	fmt.Printf("\n处理完成，耗时：%v\n新增：%d 更新：%d 跳过：%d 失败：%d\n",
		time.Since(procStartTime), len(addList), len(updateList), len(skipList), len(failList))
}

func doDecrypt() {
	empty := len(mainBook) == 0
	if empty {
		fmt.Println("仓库暂无数据")
		return
	}
	patternInput, err := readPrompt("通配符过滤（cs/*;*.txt）：")
	if err != nil || patternInput == "" {
		return
	}
	patterns := splitPatterns(patternInput)
	if len(patterns) == 0 {
		return
	}
	list, err := matchBookMultiPattern(mainBook, patterns)
	if err != nil {
		fmt.Printf("匹配错误：%v\n", err)
		return
	}
	if len(list) == 0 {
		fmt.Println("没有匹配文件")
		return
	}
	printEntryMatchList(list)
	selectionInput, err := readPrompt("\n选择序号（all / 1;3;5-7）：")
	if err != nil || selectionInput == "" {
		return
	}
	sel, err := parseSelection(selectionInput, len(list))
	if err != nil {
		fmt.Println(err)
		return
	}
	procStartTime := time.Now()
	tasks := make([]*Task, 0, len(sel))
	for _, idx := range sel {
		entry := list[idx-1]
		tasks = append(tasks, &Task{
			typ:      TaskDecrypt,
			relPath:  entry.RelPath,
			entry:    entry,
			progress: taskProgress,
		})
	}
	fmt.Printf("正在执行 %d 个解密任务，请勿关闭...\n", len(tasks))
	results := submitTasks(tasks)
	var okList, failList []string
	for _, taskResultItem := range results {
		if !taskResultItem.ok {
			failList = append(failList, fmt.Sprintf("[失败] %s：%v", taskResultItem.relPath, taskResultItem.err))
		} else {
			okList = append(okList, fmt.Sprintf("[还原] %s ok", taskResultItem.relPath))
		}
	}
	printResultGroups("解密明细", []resultGroup{
		{"成功", okList},
		{"失败", failList},
	})
	fmt.Printf("\n解密完成，耗时：%v\n还原：%d 失败：%d\n",
		time.Since(procStartTime), len(okList), len(failList))
}

func doDelete() {
	empty := len(mainBook) == 0
	if empty {
		fmt.Println("仓库暂无数据")
		return
	}
	patternInput, err := readPrompt("通配符过滤（cs/*;*.txt）：")
	if err != nil || patternInput == "" {
		return
	}
	patterns := splitPatterns(patternInput)
	if len(patterns) == 0 {
		return
	}
	list, err := matchBookMultiPattern(mainBook, patterns)
	if err != nil {
		fmt.Printf("匹配错误：%v\n", err)
		return
	}
	if len(list) == 0 {
		fmt.Println("没有匹配文件")
		return
	}
	printEntryMatchList(list)
	selectionInput, err := readPrompt("\n选择序号（all / 1;3;5-7）：")
	if err != nil || selectionInput == "" {
		return
	}
	sel, err := parseSelection(selectionInput, len(list))
	if err != nil {
		fmt.Println(err)
		return
	}
	procStartTime := time.Now()
	tasks := make([]*Task, 0, len(sel))
	for _, idx := range sel {
		entry := list[idx-1]
		tasks = append(tasks, &Task{
			typ:      TaskDelete,
			relPath:  entry.RelPath,
			entry:    entry,
			progress: taskProgress,
		})
	}
	fmt.Printf("正在执行 %d 个删除任务，请勿关闭...\n", len(tasks))
	results := submitTasks(tasks)
	var okList, failList []string
	for _, taskResultItem := range results {
		if taskResultItem.ok {
			if entry, has := mainBook[taskResultItem.blobID]; has {
				wipeBytes(entry.FEK)
				delete(mainBook, taskResultItem.blobID)
			}
			okList = append(okList, fmt.Sprintf("[删除] %s ok", taskResultItem.relPath))
		} else {
			failList = append(failList, fmt.Sprintf("[失败] %s：%v", taskResultItem.relPath, taskResultItem.err))
		}
	}
	printResultGroups("删除明细", []resultGroup{
		{"成功", okList},
		{"失败", failList},
	})
	if err := saveMainBook(); err != nil {
		fmt.Printf("\n保存仓库失败：%v\n", err)
		return
	}
	fmt.Printf("\n删除完成，耗时：%v\n，删除：%d 失败：%d\n",
		time.Since(procStartTime), len(okList), len(failList))
}

func doChangePassword() {
	oldPwd, err := readPassword("输入旧密码：")
	if err != nil {
		return
	}
	tmpBook, err := decryptBook(oldPwd, bookPath)
	wipeBytes(oldPwd)
	if err != nil {
		fmt.Println("旧密码错误：", err)
		return
	}
	newPwd, err := readNewPassword()
	if err != nil {
		fmt.Println(err)
		destroyBook(tmpBook)
		return
	}
	if err := encryptBook(tmpBook, newPwd, bookPath); err != nil {
		fmt.Printf("\n保存仓库失败：%v\n", err)
		wipeBytes(newPwd)
		destroyBook(tmpBook)
		return
	}
	destroyBook(mainBook)
	mainBook = tmpBook
	wipeBytes(mainPwd)
	mainPwd = newPwd
	fmt.Println("\n修改密码成功。")
}

func doRenameBook() {
	if bookPath == "" {
		fmt.Println("未打开仓库，无法修改密码本名称。")
		return
	}
	bookDir := filepath.Dir(bookPath)
	oldBase := filepath.Base(bookPath)
	input, err := readPrompt("请输入新文件名：")
	if err != nil {
		fmt.Println("操作取消")
		return
	}
	newInput := strings.TrimSpace(input)
	if newInput == "" {
		fmt.Println("未输入，不修改。")
		return
	}
	ext := filepath.Ext(newInput)
	if strings.ToLower(ext) != bookSuffix {
		newInput = strings.TrimSuffix(newInput, ext) + bookSuffix
	}
	if newInput == oldBase {
		fmt.Println("新旧文件名相同，无需修改。")
		return
	}
	newBookPath := filepath.Join(bookDir, newInput)
	if _, err := os.Stat(newBookPath); err == nil {
		fmt.Printf("错误：目标文件 %s 已经存在，禁止覆盖。\n", newInput)
		return
	}
	err = os.Rename(bookPath, newBookPath)
	if err != nil {
		fmt.Printf("重命名失败: %v\n", err)
		return
	}
	bookPath = newBookPath
	fmt.Println("重命名成功。")
}

func doSync() {
	targetDir, err := readPrompt("输入目标仓库根目录：")
	if err != nil || targetDir == "" {
		return
	}
	targetAbs, err := filepath.Abs(targetDir)
	if err != nil {
		fmt.Printf("\n解析目录失败：%v\n", err)
		return
	}
	targetRepoAbs, _, _ := repoPaths(targetAbs)
	hasBook, err := hasAnyBook(targetRepoAbs)
	if err != nil {
		fmt.Printf("\n扫描目标目录失败：%v\n", err)
		return
	}
	var dstBook PasswordBook
	var dstPwd []byte
	var dstBookPath string
	var dstBlobDir string
	if !hasBook {
		confirmAnswer, err := readPrompt("目标目录无仓库，是否创建？(y/n)：")
		if err != nil || strings.ToLower(confirmAnswer) != "y" {
			fmt.Println("取消同步")
			return
		}
		pwd, err := readNewPassword()
		if err != nil {
			fmt.Println(err)
			return
		}
		bk, err := initRepo(targetAbs, pwd)
		if err != nil {
			fmt.Printf("\n创建仓库失败：%v\n", err)
			return
		}
		dstBook = bk
		dstPwd = pwd
		_, dstBookPath, dstBlobDir = repoPaths(targetAbs)
	} else {
		b, p, selectedBookPath, err := unlockRepoAt(targetAbs)
		if err != nil {
			fmt.Printf("\n打开仓库失败：%v\n", err)
			return
		}
		dstBook = b
		dstPwd = p
		dstBookPath = selectedBookPath
		_, _, dstBlobDir = repoPaths(targetAbs)
	}
	var syncWorkItemList []syncWorkItem
	for _, srcEntry := range mainBook {
		dstEntry := findEntryByRelPath(dstBook, srcEntry.RelPath)
		if dstEntry != nil && dstEntry.Meta != nil && srcEntry.Meta != nil &&
			dstEntry.Meta.MTime.Equal(srcEntry.Meta.MTime) {
			continue
		}
		syncWorkItemList = append(syncWorkItemList, syncWorkItem{rel: srcEntry.RelPath, srcEnt: srcEntry})
	}
	skippedCnt := len(mainBook) - len(syncWorkItemList)
	fmt.Printf("\n==== 预检查结果 ====\n")
	fmt.Printf("待同步数量：%d\n", len(syncWorkItemList))
	fmt.Printf("跳过数量：%d\n\n", skippedCnt)
	if len(syncWorkItemList) == 0 {
		fmt.Println("没有需要同步的文件。")
		wipeBytes(dstPwd)
		destroyBook(dstBook)
		return
	}
	confirm, err := readPrompt("确认同步？(y/n)：")
	if err != nil || strings.ToLower(confirm) != "y" {
		fmt.Println("已取消同步。")
		wipeBytes(dstPwd)
		destroyBook(dstBook)
		return
	}
	procStartTime := time.Now()
	syncRes := syncBookToOther(mainBook, dstBook, blobDir, dstBlobDir)
	err = encryptBook(dstBook, dstPwd, dstBookPath)
	wipeBytes(dstPwd)
	destroyBook(dstBook)
	if err != nil {
		fmt.Printf("\n保存目标仓库失败：%v\n", err)
		return
	}
	printResultGroups("同步拷贝明细", []resultGroup{
		{"新增", syncRes.addList},
		{"更新", syncRes.updateList},
		{"失败", syncRes.failList},
	})
	fmt.Printf("\n同步完成，耗时：%v\n新增：%d 更新：%d 跳过：%d 失败：%d 待移除：%d\n",
		time.Since(procStartTime), len(syncRes.addList), len(syncRes.updateList),
		syncRes.skipped, len(syncRes.failList), len(syncRes.toRemove))
}

type orphanRec struct {
	bid     string
	relPath string
}

func doCleanRepo() {
	if bookPath == "" {
		fmt.Println("未打开仓库，无法扫描blob")
		return
	}
	_, _, blobDir := repoPaths(workDir)
	validBlobInBook := make(map[string]bool)
	for blobID := range mainBook {
		validBlobInBook[blobID] = true
	}
	existBlobOnDisk := make(map[string]string)
	subDirEntries, err := os.ReadDir(blobDir)
	if err != nil {
		fmt.Printf("读取blob目录失败: %v\n", err)
		return
	}
	for _, subDirEntry := range subDirEntries {
		if !subDirEntry.IsDir() {
			continue
		}
		subDirPath := filepath.Join(blobDir, subDirEntry.Name())
		innerDirEntries, errInner := os.ReadDir(subDirPath)
		if errInner != nil {
			fmt.Printf("读取子目录 %s 失败: %v\n", subDirPath, errInner)
			continue
		}
		for _, dirEntry := range innerDirEntries {
			if dirEntry.IsDir() {
				continue
			}
			fName := dirEntry.Name()
			if filepath.Ext(fName) != blockSuffix {
				continue
			}
			bid := strings.TrimSuffix(fName, blockSuffix)
			existBlobOnDisk[bid] = filepath.Join(subDirPath, fName)
		}
	}
	var orphanDiskFiles []string
	var orphanRecords []orphanRec
	for bid, filePath := range existBlobOnDisk {
		if !validBlobInBook[bid] {
			orphanDiskFiles = append(orphanDiskFiles, filePath)
		}
	}
	for bid, entry := range mainBook {
		if _, ok := existBlobOnDisk[bid]; !ok {
			orphanRecords = append(orphanRecords, orphanRec{bid: bid, relPath: entry.RelPath})
		}
	}
	if len(orphanDiskFiles) > 0 {
		fmt.Println("\n==== 孤儿文件（文件存在，密码本无记录） ====")
		for i, fp := range orphanDiskFiles {
			fmt.Printf("  [%d] %s\n", i+1, fp)
		}
		ans, err := readPrompt(fmt.Sprintf("\n共 %d 个，确认删除文件?(y/n): ", len(orphanDiskFiles)))
		if err == nil && strings.ToLower(strings.TrimSpace(ans)) == "y" {
			var delOk, delFail []string
			for _, fp := range orphanDiskFiles {
				err := os.Remove(fp)
				if err != nil {
					delFail = append(delFail, fmt.Sprintf("[失败] %s %v", fp, err))
				} else {
					delOk = append(delOk, fmt.Sprintf("[成功] %s", fp))
				}
			}
			printResultGroups("删除结果", []resultGroup{
				{"成功", delOk},
				{"失败", delFail},
			})
		}
	} else {
		fmt.Println("\n未发现孤儿文件。")
	}
	if len(orphanRecords) > 0 {
		fmt.Println("\n==== 孤儿记录（密码本存在，文件丢失）====\n", len(orphanRecords))
		for i, it := range orphanRecords {
			fmt.Printf("  [%d] %s\n", i+1, it.relPath)
		}
		ans, err := readPrompt(fmt.Sprintf("\n共 %d 条，确认删除记录?(y/n): ", len(orphanRecords)))
		if err == nil && strings.ToLower(strings.TrimSpace(ans)) == "y" {
			var recOk int
			for _, it := range orphanRecords {
				entry, has := mainBook[it.bid]
				if has {
					wipeBytes(entry.FEK)
					delete(mainBook, it.bid)
					recOk++
				}
			}
			if recOk > 0 {
				if err := saveMainBook(); err != nil {
					fmt.Printf("\n保存密码本失败: %v\n", err)
				}
			}
		}
	} else {
		fmt.Println("未发现孤儿记录。")
	}
	subEnts, _ := os.ReadDir(blobDir)
	for _, subEnt := range subEnts {
		if !subEnt.IsDir() {
			continue
		}
		subDir := filepath.Join(blobDir, subEnt.Name())
		innerEnt, errInner := os.ReadDir(subDir)
		if errInner != nil {
			continue
		}
		if len(innerEnt) == 0 {
			_ = os.Remove(subDir)
		}
	}
	fmt.Println("\n扫描清理完成。")
}

type resultGroup struct {
	title string
	lines []string
}

func printResultGroups(heading string, groups []resultGroup) {
	fmt.Printf("\n==== %s ====\n", heading)
	first := true
	for _, g := range groups {
		if len(g.lines) == 0 {
			continue
		}
		if !first {
			fmt.Println()
		}
		fmt.Printf("【%s】\n", g.title)
		for i, s := range g.lines {
			fmt.Printf("[%d] %s\n", i+1, s)
		}
		first = false
	}
}

func splitPatterns(input string) []string {
	var out []string
	for segment := range strings.SplitSeq(input, ";") {
		if ts := strings.TrimSpace(segment); ts != "" {
			out = append(out, ts)
		}
	}
	return out
}

type cellItem struct {
	label string
	value string
}

func calcDisplayWidth(s string) int {
	w := 0
	for _, r := range s {
		switch {
		case r >= 0x4E00 && r <= 0x9FFF:
			w += 2
		default:
			w += 1
		}
	}
	return w
}

func showOnCell(items []cellItem, kSpace, cSpace string) {
	maxLblLeft := 0
	maxCelllRight := 0
	maxLb2Left := 0
	for i, p := range items {
		lw := calcDisplayWidth(p.label)
		if i%2 == 0 {
			if lw > maxLblLeft {
				maxLblLeft = lw
			}
			cw := calcDisplayWidth(p.value)
			if cw > maxCelllRight {
				maxCelllRight = cw
			}
		} else {
			if lw > maxLb2Left {
				maxLb2Left = lw
			}
		}
	}
	for i := 0; i < len(items); i += 2 {
		p0 := items[i]
		pad0 := maxLblLeft - calcDisplayWidth(p0.label)
		cell0 := maxCelllRight - calcDisplayWidth(p0.value)
		line := strings.Repeat(" ", pad0) + p0.label + kSpace + p0.value + strings.Repeat(" ", cell0)
		if i+1 < len(items) {
			p1 := items[i+1]
			pad1 := maxLb2Left - calcDisplayWidth(p1.label)
			line += cSpace + strings.Repeat(" ", pad1) + p1.label + kSpace + p1.value
		}
		fmt.Println(line)
	}
}

func showTitle() {
	var items []cellItem
	items = append(items, cellItem{"工作目录", workDir})
	items = append(items, cellItem{"并发数", strconv.Itoa(workerPoolSize)})
	items = append(items, cellItem{"记录总数", strconv.Itoa(len(mainBook))})
	if bookPath != "" {
		items = append(items, cellItem{"密码本", filepath.Base(bookPath)})
	}
	const lineTotalLen = 50
	appInfo := fmt.Sprintf(" %s %s ", appName, appVersion)
	infoW := calcDisplayWidth(appInfo)
	remain := lineTotalLen - infoW
	left := 10
	right := remain - left
	headerLine := strings.Repeat("=", left) + appInfo + strings.Repeat("=", right)
	fmt.Printf("\n%s\n", headerLine)
	showOnCell(items, "：", "    ")
	fmt.Printf("%s\n", strings.Repeat("=", lineTotalLen))
}

type menuItem struct {
	label  string
	action func()
}

func showInitPrompt() {
	showTitle()
	fmt.Println("1. 创建仓库")
	fmt.Println("0. 退出")
	fmt.Print("请选择：")
}

func printHelp(exeName string) {
	fmt.Println("文件加密工具，用法：")
	fmt.Printf("  %s              # 使用当前目录作为仓库目录\n", exeName)
	fmt.Printf("  %s DIR          # 指定仓库所在目录，示例：%s D:\\myrepo\n", exeName, exeName)
	fmt.Printf("  %s -w <DRIVE>:  # 擦除指定分区空余空间，示例：%s -w E:\n", exeName, exeName)
	fmt.Printf("  %s -h|--help    # 显示帮助\n", exeName)
}

func main() {
	exePath, err := os.Executable()
	var exeName string
	if err == nil {
		exeName = strings.ToLower(filepath.Base(exePath))
		skipSystemNames[exeName] = true
	}
	var targetWorkDir string
	switch len(os.Args) {
	case 1:
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Println("获取当前目录失败：", err)
			return
		}
		targetWorkDir = cwd
	case 2:
		arg1 := os.Args[1]
		if arg1 == "-h" || arg1 == "--help" {
			printHelp(exeName)
			return
		}
		targetWorkDir = arg1
		stat, err := os.Stat(targetWorkDir)
		if err != nil {
			fmt.Printf("目录 %q 访问失败：%v\n", targetWorkDir, err)
			return
		}
		if !stat.IsDir() {
			fmt.Printf("%q 不是目录\n", targetWorkDir)
			return
		}
	case 3:
		arg1 := os.Args[1]
		if arg1 != "-w" {
			printHelp(exeName)
			return
		}
		doWipeFree(os.Args[2])
		return
	default:
		printHelp(exeName)
		return
	}
	if err := detectWorkDir(targetWorkDir); err != nil {
		fmt.Println("初始化工作目录失败：", err)
		return
	}
	workerPoolSize = max(runtime.NumCPU()*2, 2)
	taskProgress = &TaskProgress{}
	taskChan = make(chan *Task, workerPoolSize)
	for i := 0; i < workerPoolSize; i++ {
		go workerLoop()
	}
	hasBook, err := hasAnyBook(repoDir)
	if err != nil {
		fmt.Println("扫描仓库失败：", err)
		return
	}
	if !hasBook {
		showInitPrompt()
		ans, err := readPrompt("")
		if err != nil || ans != "1" {
			fmt.Println("退出")
			return
		}
		if err := os.MkdirAll(repoDir, 0755); err != nil {
			fmt.Println("初始化失败：", err)
			return
		}
		if err := os.MkdirAll(blobDir, 0755); err != nil {
			fmt.Println("初始化失败：", err)
			return
		}
		p, err := readNewPassword()
		if err != nil {
			fmt.Println(err)
			return
		}
		book, err := initRepo(workDir, p)
		if err != nil {
			fmt.Println("初始化失败：", err)
			return
		}
		mainPwd = p
		mainBook = book
		bookPath = filepath.Join(repoDir, defaultBookName)
		if err := saveMainBook(); err != nil {
			fmt.Println("保存失败：", err)
			return
		}
		fmt.Println("仓库初始化完成")
	} else {
		showTitle()
		b, p, selectedPath, err := unlockRepoAt(workDir)
		if err != nil {
			fmt.Println("解锁失败：", err)
			return
		}
		mainBook = b
		mainPwd = p
		bookPath = selectedPath
	}
	mainMenu := []menuItem{
		{label: "查看文件列表", action: doList},
		{label: "查看目录列表", action: doListDir},
		{label: "添加/更新", action: doEncrypt},
		{label: "解密", action: doDecrypt},
		{label: "删除", action: doDelete},
		{label: "修改密码", action: doChangePassword},
		{label: "重命名密码本", action: doRenameBook},
		{label: "同步到其他仓库", action: doSync},
		{label: "清理仓库", action: doCleanRepo},
	}
	var menuPair []cellItem
	for i, v := range mainMenu {
		menuPair = append(menuPair, cellItem{
			label: strconv.Itoa(i + 1),
			value: v.label,
		})
	}
	menuPair = append(menuPair, cellItem{label: "0", value: "退出"})
menuLoop:
	for {
		showTitle()
		showOnCell(menuPair, ". ", "    ")
		fmt.Print("请选择：")
		selStr, err := readPrompt("")
		if err != nil {
			break
		}
		sel, err := strconv.Atoi(selStr)
		if err != nil {
			continue
		}
		if sel == 0 {
			break menuLoop
		}
		if sel <= 0 || sel > len(mainMenu) {
			fmt.Println("无效选项，请重新输入")
			continue
		}
		mainMenu[sel-1].action()
	}

	close(taskChan)
	destroyMainBook()
	wipeBytes(mainPwd)
	mainPwd = nil
	fmt.Printf("\n退出 %s\n", appName)
}
