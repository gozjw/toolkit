package main

import (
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
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/argon2"
	"golang.org/x/sys/windows"
	"golang.org/x/term"
)

const (
	AppVersion   = "v1.23.0"
	fekLen       = 32
	saltBookLen  = 16
	nonceBookLen = 12
	noncePerBlk  = 12
	tagSize      = 16
	blockSize    = 1 << 20 // 1 MiB
	repoFolder   = ".gsto"
	bookName     = "book.gs"
)

var (
	workRoot  string
	repoDir   string
	repoAbs   string
	bookPath  string
	blobRoot  string
	mainPwd   []byte
	cacheBook PasswordBook
	unlocked  bool

	bufPool = sync.Pool{
		New: func() any {
			return make([]byte, blockSize)
		},
	}
)

type FileMeta struct {
	MTime time.Time `json:"mtime"`
	CTime time.Time `json:"ctime,omitzero"`
}

type BookEntry struct {
	RelPath string    `json:"relpath"`
	BlobID  string    `json:"blob_id"`
	FEK     []byte    `json:"fek"`
	Meta    *FileMeta `json:"meta,omitempty"`
}

type PasswordBook map[string]BookEntry

func wipeBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func blobIDToBlobPath(baseDir, blobID string) string {
	var prefix string
	if len(blobID) >= 2 {
		prefix = blobID[:2]
	} else {
		prefix = "00"
	}
	return filepath.Join(baseDir, prefix, blobID+".enc")
}

func ensureBlobDirByID(baseDir, blobID string) error {
	p := blobIDToBlobPath(baseDir, blobID)
	return os.MkdirAll(filepath.Dir(p), 0755)
}

func repoExists(base string) bool {
	p := filepath.Join(base, repoFolder, bookName)
	_, err := os.Stat(p)
	return err == nil
}

func repoPaths(base string) (dir, abs, book, blob string) {
	dir = filepath.Join(base, repoFolder)
	abs, _ = filepath.Abs(dir)
	book = filepath.Join(dir, bookName)
	blob = filepath.Join(dir, "blob")
	return
}

func detectCurrentDir() error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	workRoot, err = filepath.Abs(cwd)
	if err != nil {
		return err
	}
	repoDir, repoAbs, bookPath, blobRoot = repoPaths(workRoot)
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
	ft := windows.Filetime{}
	ft.LowDateTime = uint32(meta.CTime.UnixNano())
	ft.HighDateTime = uint32(meta.CTime.UnixNano() >> 32)
	_ = windows.SetFileTime(h, &ft, nil, nil)
}

func workRootRelativeMustUnderRootNotInRepo(absFile string) (string, error) {
	fAbs, err := filepath.Abs(absFile)
	if err != nil {
		return "", err
	}
	rootSlash := filepath.ToSlash(workRoot)
	fileSlash := filepath.ToSlash(fAbs)
	repoSlash := filepath.ToSlash(repoAbs)

	if fileSlash != rootSlash && !strings.HasPrefix(fileSlash, rootSlash+"/") {
		return "", errors.New("文件不在仓库目录下，禁止添加")
	}
	if fileSlash == repoSlash || strings.HasPrefix(fileSlash, repoSlash+"/") {
		return "", errors.New(".gsto 内部文件不允许加密")
	}

	rel, err := filepath.Rel(workRoot, fAbs)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

func isDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

func readNumber(s string, start int) (uint64, int) {
	var v uint64
	i := start
	for i < len(s) && isDigit(s[i]) {
		v = v*10 + uint64(s[i]-'0')
		i++
	}
	return v, i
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

// matchAnyPattern 判断字符串是否匹配patterns数组中任意一个glob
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

// matchBookMultiPattern 在密码本内多glob条件匹配，命中任意一条即返回，结果自动排序
func matchBookMultiPattern(book PasswordBook, patterns []string) ([]string, error) {
	start := time.Now()
	set := make(map[string]struct{})
	for rel := range book {
		ok, err := matchAnyPattern(rel, patterns)
		if err != nil {
			return nil, err
		}
		if ok {
			set[rel] = struct{}{}
		}
	}
	res := make([]string, 0, len(set))
	for k := range set {
		res = append(res, k)
	}
	sort.Slice(res, func(p, q int) bool {
		return naturalLess(res[p], res[q])
	})
	fmt.Printf("匹配完成，耗时：%v，匹配数量：%d\n", time.Since(start), len(res))
	return res, nil
}

// scanLocalGlob 本地文件扫描，支持多pattern，命中任意一个即匹配，自动去重
func scanLocalGlob(patterns []string) ([]string, error) {
	start := time.Now()
	set := make(map[string]struct{})

	err := filepath.Walk(workRoot, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			if filepath.Base(p) == repoFolder {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(workRoot, p)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)

		m, err := matchAnyPattern(relSlash, patterns)
		if err != nil {
			return err
		}
		if m {
			set[relSlash] = struct{}{}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	list := make([]string, 0, len(set))
	for k := range set {
		list = append(list, k)
	}
	sort.Slice(list, func(p, q int) bool {
		return naturalLess(list[p], list[q])
	})
	fmt.Printf("扫描完成，耗时：%v，匹配数量：%d\n", time.Since(start), len(list))
	return list, nil
}

func printMatchList(list []string) {
	fmt.Println("\n匹配列表：")
	for i, rel := range list {
		fmt.Printf("%-4d %s\n", i+1, rel)
	}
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
	salt := randBytes(saltBookLen)
	key := deriveBookKey(password, salt)
	blk, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return err
	}
	nonce := randBytes(nonceBookLen)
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
	head := make([]byte, saltBookLen+nonceBookLen)
	if _, err := io.ReadFull(f, head); err != nil {
		return nil, errors.New("密码本文件无效")
	}
	salt := head[:saltBookLen]
	nonce := head[saltBookLen:]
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
	return book, nil
}

func initRepo(base string, pwd []byte) (PasswordBook, error) {
	dir, _, book, blob := repoPaths(base)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(blob, 0755); err != nil {
		return nil, err
	}
	bk := make(PasswordBook)
	if err := encryptBook(bk, pwd, book); err != nil {
		return nil, err
	}
	return bk, nil
}

func readPrompt(prompt string) (string, error) {
	fmt.Print(prompt)
	var line string
	_, err := fmt.Scanln(&line)
	return strings.TrimSpace(line), err
}

func readPassword(prompt string) ([]byte, error) {
	fmt.Print(prompt)
	fd := int(os.Stdin.Fd())
	b, err := term.ReadPassword(fd)
	fmt.Println()
	return b, err
}

func readNewPassword() ([]byte, error) {
	for {
		p1, err := readPassword("设置密码：")
		if err != nil {
			return nil, err
		}
		if len(p1) == 0 {
			fmt.Println("密码不能为空，请重新输入。\n")
			continue
		}
		p2, err := readPassword("确认密码：")
		if err != nil {
			return nil, err
		}
		if string(p1) == string(p2) {
			return p1, nil
		}
		fmt.Println("两次输入密码不一致，请重新输入。\n")
	}
}

func unlockRepoAt(base string) (PasswordBook, []byte, error) {
	_, _, bookFile, _ := repoPaths(base)
	p, err := readPassword("请输入密码：")
	if err != nil {
		return nil, nil, err
	}
	b, err := decryptBook(p, bookFile)
	return b, p, err
}

func openOrInitTargetRepo(targetBase string) (PasswordBook, []byte, error) {
	absBase, err := filepath.Abs(targetBase)
	if err != nil {
		return nil, nil, err
	}
	if repoExists(absBase) {
		return unlockRepoAt(absBase)
	}
	fmt.Println("目录暂无仓库，将新建。")
	pwd, err := readNewPassword()
	if err != nil {
		return nil, nil, err
	}
	bk, err := initRepo(absBase, pwd)
	return bk, pwd, err
}

func copyBlob(srcBlob, dstBlob string) error {
	if err := os.Link(srcBlob, dstBlob); err == nil {
		return nil
	}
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

func syncBookToOther(srcBook PasswordBook, srcBlobDir string, dstBase string, dstBook PasswordBook, dstPwd []byte) error {
	start := time.Now()
	_, _, dstBookPath, dstBlobDir := repoPaths(dstBase)
	var added, updated, skipped, failed, removed int

	for rel, srcEnt := range srcBook {
		dstEnt, have := dstBook[rel]
		if have && dstEnt.Meta != nil && srcEnt.Meta != nil && dstEnt.Meta.MTime.Equal(srcEnt.Meta.MTime) {
			skipped++
			continue
		}
		if err := ensureBlobDirByID(dstBlobDir, srcEnt.BlobID); err != nil {
			fmt.Printf("[失败] %s 创建blob目录：%v\n", rel, err)
			failed++
			continue
		}
		srcBlob := blobIDToBlobPath(srcBlobDir, srcEnt.BlobID)
		dstBlob := blobIDToBlobPath(dstBlobDir, srcEnt.BlobID)
		if err := copyBlob(srcBlob, dstBlob); err != nil {
			fmt.Printf("[失败] %s 复制blob：%v\n", rel, err)
			failed++
			continue
		}
		dstBook[rel] = srcEnt
		if have {
			fmt.Printf("[更新] %s\n", rel)
			updated++
		} else {
			fmt.Printf("[新增] %s\n", rel)
			added++
		}
	}

	var toRemove []string
	for rel := range dstBook {
		if _, ok := srcBook[rel]; !ok {
			toRemove = append(toRemove, rel)
		}
	}

	if len(toRemove) > 0 {
		fmt.Printf("\n发现目标仓库存在 %d 条源仓库没有的记录：\n", len(toRemove))
		for _, r := range toRemove {
			fmt.Println(" - " + r)
		}
		ans, err := readPrompt("是否删除这些条目？(y/n)：")
		if err == nil && strings.ToLower(ans) == "y" {
			for _, rel := range toRemove {
				ent := dstBook[rel]
				blobPath := blobIDToBlobPath(dstBlobDir, ent.BlobID)
				_ = os.Remove(blobPath)
				delete(dstBook, rel)
				fmt.Printf("[移除] %s\n", rel)
				removed++
			}
		} else {
			fmt.Println("跳过删除远端多余条目")
		}
	}

	if err := encryptBook(dstBook, dstPwd, dstBookPath); err != nil {
		return fmt.Errorf("保存目标仓库失败: %w", err)
	}
	fmt.Printf("同步完成，耗时：%v\n新增：%d，更新：%d，跳过：%d，失败：%d，移除：%d\n",
		time.Since(start), added, updated, skipped, failed, removed)
	return nil
}

func saveCacheBook() error {
	return encryptBook(cacheBook, mainPwd, bookPath)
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

// encryptStream 计数器nonce：8字节大端counter +4字节0填充，12字节
func encryptStream(in io.Reader, out io.Writer, fek []byte) error {
	blkCipher, err := aes.NewCipher(fek)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(blkCipher)
	if err != nil {
		return err
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(blockSize))
	if _, err := out.Write(hdr[:]); err != nil {
		return err
	}
	var counter uint64 = 0
	nonceBuf := make([]byte, 12)
	for {
		buf := bufPool.Get().([]byte)
		n, err := in.Read(buf)
		if n > 0 {
			binary.BigEndian.PutUint64(nonceBuf[0:8], counter)
			copy(nonceBuf[8:12], []byte{0, 0, 0, 0})
			ct := gcm.Seal(nil, nonceBuf, buf[:n], nil)
			if _, err := out.Write(nonceBuf); err != nil {
				bufPool.Put(buf)
				return err
			}
			if _, err := out.Write(ct); err != nil {
				bufPool.Put(buf)
				return err
			}
			counter++
		}
		bufPool.Put(buf)
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func decryptStream(in io.Reader, out io.Writer, fek []byte) error {
	blkCipher, err := aes.NewCipher(fek)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(blkCipher)
	if err != nil {
		return err
	}
	var hdr [4]byte
	if _, err := io.ReadFull(in, hdr[:]); err != nil {
		return errors.New("读取加密头失败")
	}
	expectBlockSize := binary.BigEndian.Uint32(hdr[:])
	if expectBlockSize != uint32(blockSize) {
		return errors.New("块大小不匹配")
	}
	for {
		nonce := make([]byte, noncePerBlk)
		if _, err := io.ReadFull(in, nonce); err != nil {
			if err == io.EOF {
				break
			}
			return err
		}
		ctBuf := make([]byte, blockSize+tagSize)
		n, err := in.Read(ctBuf)
		if err != nil && err != io.EOF {
			return err
		}
		if n == 0 {
			break
		}
		plain, err := gcm.Open(nil, nonce, ctBuf[:n], nil)
		if err != nil {
			return errors.New("块校验失败，文件损坏或密钥错误")
		}
		if _, err := out.Write(plain); err != nil {
			return err
		}
		if err == io.EOF {
			break
		}
	}
	return nil
}

func encryptSingleFileStream(relSlash string) (BookEntry, error) {
	absPath := filepath.Join(workRoot, filepath.FromSlash(relSlash))
	statInfo, err := os.Stat(absPath)
	if err != nil {
		return BookEntry{}, err
	}
	if statInfo.IsDir() {
		return BookEntry{}, errors.New("不是文件")
	}
	rel, err := workRootRelativeMustUnderRootNotInRepo(absPath)
	if err != nil {
		return BookEntry{}, err
	}
	meta, err := getFileMeta(absPath)
	if err != nil {
		return BookEntry{}, err
	}

	oldEntry, existed := cacheBook[rel]
	var blobID string
	if existed {
		blobID = oldEntry.BlobID
	} else {
		u := uuid.New()
		blobID = hex.EncodeToString(u[:])
	}

	fek := randBytes(fekLen)
	outFull := blobIDToBlobPath(blobRoot, blobID)
	if err := ensureBlobDirByID(blobRoot, blobID); err != nil {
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

func decryptSingleFileStream(outRoot string, rel string, entry BookEntry) error {
	encPath := blobIDToBlobPath(blobRoot, entry.BlobID)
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

func parseSelection(input string, maxN int) ([]int, error) {
	input = strings.ToLower(input)
	if input == "all" || input == "a" {
		var res []int
		for i := 1; i <= maxN; i++ {
			res = append(res, i)
		}
		return res, nil
	}
	var out []int
	parts := strings.SplitSeq(input, ";")
	for p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.Contains(p, "-") {
			rr := strings.SplitN(p, "-", 2)
			s, err := strconv.Atoi(strings.TrimSpace(rr[0]))
			if err != nil {
				return nil, fmt.Errorf("无效范围 %q", p)
			}
			e, err := strconv.Atoi(strings.TrimSpace(rr[1]))
			if err != nil {
				return nil, fmt.Errorf("无效范围 %q", p)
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
			n, err := strconv.Atoi(strings.TrimSpace(p))
			if err != nil {
				return nil, fmt.Errorf("无效序号 %q", p)
			}
			if n < 1 || n > maxN {
				return nil, fmt.Errorf("序号 %d 超出范围", n)
			}
			out = append(out, n)
		}
	}
	return out, nil
}

// destroyCacheBook 退出前销毁cacheBook，FEK内存置零，map清空
func destroyCacheBook() {
	for k, ent := range cacheBook {
		for i := range ent.FEK {
			ent.FEK[i] = 0
		}
		delete(cacheBook, k)
	}
	cacheBook = nil
	unlocked = false
}

func showTitle() {
	fmt.Printf("\n=================================\n")
	fmt.Printf("程序名称：gsto\n")
	fmt.Printf("程序版本：%s\n", AppVersion)
	fmt.Printf("工作目录：%s\n", workRoot)
	total := len(cacheBook)
	if total > 0 {
		fmt.Printf("文件总数：%d\n", total)
	}
	fmt.Printf("=================================\n")
}

func showMainMenu() {
	showTitle()
	fmt.Println("1. 添加/更新")
	fmt.Println("2. 解密")
	fmt.Println("3. 删除")
	fmt.Println("4. 修改密码")
	fmt.Println("5. 同步仓库")
	fmt.Println("0. 退出")
	fmt.Print("请选择：")
}

func showInitPrompt() {
	showTitle()
	fmt.Println("1. 创建仓库")
	fmt.Println("0. 退出")
	fmt.Print("请选择：")
}

func main() {
	if err := detectCurrentDir(); err != nil {
		fmt.Println("获取当前目录失败：", err)
		return
	}

	if !repoExists(workRoot) {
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
		if err := os.MkdirAll(blobRoot, 0755); err != nil {
			fmt.Println("初始化失败：", err)
			return
		}
		p, err := readNewPassword()
		if err != nil {
			fmt.Println(err)
			return
		}
		book := make(PasswordBook)
		mainPwd = p
		cacheBook = book
		unlocked = true
		if err := saveCacheBook(); err != nil {
			fmt.Println("保存失败：", err)
			return
		}
		fmt.Println("仓库初始化完成")
	} else {
		showTitle()
		b, p, err := unlockRepoAt(workRoot)
		if err != nil {
			fmt.Println("解锁失败：", err)
			return
		}
		cacheBook = b
		mainPwd = p
		unlocked = true
	}

menuLoop:
	for {
		showMainMenu()
		selStr, err := readPrompt("")
		if err != nil {
			break
		}
		switch selStr {
		case "1":
			patInput, err := readPrompt("通配符搜索（cs/*;*.txt）：")
			if err != nil || patInput == "" {
				continue
			}
			rawParts := strings.Split(patInput, ";")
			var patterns []string
			for _, s := range rawParts {
				ts := strings.TrimSpace(s)
				if ts != "" {
					patterns = append(patterns, ts)
				}
			}
			if len(patterns) == 0 {
				continue
			}

			list, err := scanLocalGlob(patterns)
			if err != nil {
				fmt.Printf("扫描错误：%v\n", err)
				continue
			}
			if len(list) == 0 {
				fmt.Println("没有匹配本地文件")
				continue
			}
			printMatchList(list)
			selInput, err := readPrompt("选择序号（all / 1;3;5‑7）：")
			if err != nil || selInput == "" {
				continue
			}
			sel, err := parseSelection(selInput, len(list))
			if err != nil {
				fmt.Println(err)
				continue
			}
			procStart := time.Now()
			var cntAdd, cntUpdate, cntSkip int
			for _, idx := range sel {
				relSlash := list[idx-1]
				_, existed := cacheBook[relSlash]
				ent, err := encryptSingleFileStream(relSlash)
				if err != nil {
					fmt.Printf("[跳过] %s：%v\n", relSlash, err)
					cntSkip++
					continue
				}
				if existed {
					fmt.Printf("[更新] %s\n", ent.RelPath)
					cntUpdate++
				} else {
					fmt.Printf("[新增] %s\n", ent.RelPath)
					cntAdd++
				}
				cacheBook[ent.RelPath] = ent
			}
			if err := saveCacheBook(); err != nil {
				fmt.Printf("\n保存仓库失败：%v\n", err)
			} else {
				fmt.Printf("\n处理完成，耗时：%v\n新增 %d，更新 %d，跳过 %d\n",
					time.Since(procStart), cntAdd, cntUpdate, cntSkip)
			}
		case "2":
			if len(cacheBook) == 0 {
				fmt.Println("仓库暂无数据")
				continue
			}
			patInput, err := readPrompt("通配符搜索（cs/*;*.txt）：")
			if err != nil || patInput == "" {
				continue
			}
			rawParts := strings.Split(patInput, ";")
			var patterns []string
			for _, s := range rawParts {
				ts := strings.TrimSpace(s)
				if ts != "" {
					patterns = append(patterns, ts)
				}
			}
			if len(patterns) == 0 {
				continue
			}
			list, err := matchBookMultiPattern(cacheBook, patterns)
			if err != nil {
				fmt.Printf("匹配错误：%v\n", err)
				continue
			}
			if len(list) == 0 {
				fmt.Println("没有匹配文件")
				continue
			}
			printMatchList(list)
			selInput, err := readPrompt("选择序号（all / 1;3;5‑7）：")
			if err != nil || selInput == "" {
				continue
			}
			sel, err := parseSelection(selInput, len(list))
			if err != nil {
				fmt.Println(err)
				continue
			}
			procStart := time.Now()
			outRoot := workRoot
			var cntOk, cntSkip int
			for _, idx := range sel {
				rel := list[idx-1]
				ent := cacheBook[rel]
				if err := decryptSingleFileStream(outRoot, rel, ent); err != nil {
					fmt.Printf("[跳过] %s：%v\n", rel, err)
					cntSkip++
				} else {
					fmt.Printf("[还原] %s\n", rel)
					cntOk++
				}
			}
			fmt.Printf("\n处理完成，耗时：%v\n还原 %d，跳过 %d\n",
				time.Since(procStart), cntOk, cntSkip)
		case "3":
			if len(cacheBook) == 0 {
				fmt.Println("仓库暂无数据")
				continue
			}
			patInput, err := readPrompt("通配符搜索（cs/*;*.txt）：")
			if err != nil || patInput == "" {
				continue
			}
			rawParts := strings.Split(patInput, ";")
			var patterns []string
			for _, s := range rawParts {
				ts := strings.TrimSpace(s)
				if ts != "" {
					patterns = append(patterns, ts)
				}
			}
			if len(patterns) == 0 {
				continue
			}
			list, err := matchBookMultiPattern(cacheBook, patterns)
			if err != nil {
				fmt.Printf("匹配错误：%v\n", err)
				continue
			}
			if len(list) == 0 {
				fmt.Println("没有匹配文件")
				continue
			}
			printMatchList(list)
			selInput, err := readPrompt("选择序号（all / 1;3;5‑7）：")
			if err != nil || selInput == "" {
				continue
			}
			sel, err := parseSelection(selInput, len(list))
			if err != nil {
				fmt.Println(err)
				continue
			}
			procStart := time.Now()
			var cntDel int
			for _, idx := range sel {
				rel := list[idx-1]
				ent := cacheBook[rel]
				p := blobIDToBlobPath(blobRoot, ent.BlobID)
				rmErr := os.Remove(p)
				delete(cacheBook, rel)
				if rmErr != nil {
					fmt.Printf("[删除记录] blob缺失 %s：%v\n", rel, rmErr)
				} else {
					fmt.Printf("[删除] %s\n", rel)
				}
				cntDel++
			}
			if err := saveCacheBook(); err != nil {
				fmt.Printf("\n保存仓库失败：%v\n", err)
			} else {
				fmt.Printf("\n处理完成，耗时：%v，删除 %d\n",
					time.Since(procStart), cntDel)
			}
		case "4":
			oldPwd, err := readPassword("输入旧密码：")
			if err != nil {
				fmt.Println(err)
				continue
			}
			tmpBook, err := decryptBook(oldPwd, bookPath)
			wipeBytes(oldPwd)
			if err != nil {
				fmt.Println("旧密码错误：", err)
				continue
			}

			newPwd, err := readNewPassword()
			if err != nil {
				fmt.Println(err)
				continue
			}

			if err := encryptBook(tmpBook, newPwd, bookPath); err != nil {
				fmt.Printf("\n保存仓库失败：%v\n", err)
				wipeBytes(newPwd)
				continue
			}
			cacheBook = tmpBook
			mainPwd = newPwd
			fmt.Println("\n主密码已更新，当前会话继续使用！")
			continue
		case "5":
			targetDir, err := readPrompt("输入目标仓库根目录：")
			if err != nil || targetDir == "" {
				continue
			}
			dstBook, dstPwd, err := openOrInitTargetRepo(targetDir)
			defer wipeBytes(dstPwd)
			if err != nil {
				fmt.Printf("\n打开/初始化目标仓库失败：%v\n", err)
				continue
			}
			err = syncBookToOther(cacheBook, blobRoot, targetDir, dstBook, dstPwd)
			wipeBytes(dstPwd)
			if err != nil {
				fmt.Printf("\n同步异常：%v\n", err)
				continue
			}
		case "0":
			break menuLoop
		default:
			fmt.Println("无效选项")
		}
	}

	destroyCacheBook()
	wipeBytes(mainPwd)
	mainPwd = nil
	fmt.Println("\n退出 gsto")
}
