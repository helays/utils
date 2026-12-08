package httpkit

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"helay.net/go/utils/v3/tools"
)

// QueryGetSlice 获取query参数，并分割
func QueryGetSlice(r *http.Request, key string, step string) []string {
	query := r.URL.Query()
	v := query.Get(key)
	if v == "" {
		return nil
	}
	return strings.Split(v, step)
}

// QueryGet 获取query参数，如果值不存在就设置默认值
func QueryGet(query url.Values, k, dfValue string) string {
	v := query.Get(k)
	return tools.Ternary(v == "", dfValue, v)
}

// QueryValid 验证query参数，如果规则不匹配就返回错误
func QueryValid(query url.Values, k string, rule *regexp.Regexp) (string, error) {
	v := query.Get(k)
	if !rule.MatchString(v) {
		return "", fmt.Errorf("参数%s值格式错误", k)
	}
	return v, nil
}

// QueryValidAll 验证query参数，所有规则都需要满足
func QueryValidAll(query url.Values, k string, rules []*regexp.Regexp) (string, error) {
	v := query.Get(k)
	for _, r := range rules {
		if !r.MatchString(v) {
			return "", fmt.Errorf("参数%s值格式错误", k)
		}
	}
	return v, nil
}

// QueryValidAny 验证query参数，只要满足其中一个规则就返回
func QueryValidAny(query url.Values, k string, rules []*regexp.Regexp) (string, error) {
	v := query.Get(k)
	for _, r := range rules {
		if r.MatchString(v) {
			return v, nil
		}
	}
	return "", fmt.Errorf("参数%s值格式错误", k)
}

// RespCloneHeader 响应复制header
func RespCloneHeader(w http.ResponseWriter, header http.Header) {
	for k, v := range header {
		for _, vv := range v {
			w.Header().Add(k, vv)
		}
	}
}

// SetDisposition 文件下载时设置 Content-Disposition（附件），文件名按 RFC5987 双写并做安全清洗。
func SetDisposition(w http.ResponseWriter, filename string) {
	SetDispositionKind(w, "attachment", filename)
}

// SetDispositionKind 设置 Content-Disposition；kind 仅接受 inline/attachment（其它按 attachment），
// filename 先经 SanitizeFileName，按 filename="..." + filename*=UTF-8”... 双写（RFC5987）。
func SetDispositionKind(w http.ResponseWriter, kind, filename string) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind != "inline" {
		kind = "attachment"
	}
	encodedFileName := url.QueryEscape(SanitizeFileName(filename))
	w.Header().Set("Content-Disposition",
		fmt.Sprintf("%s; filename=\"%s\"; filename*=UTF-8''%s", kind, encodedFileName, encodedFileName))
}

const maxSanitizedFileNameBytes = 200

// SanitizeFileName 清洗文件/目录名：去掉路径，特殊字符替换为 _，保留中英文与 - _ . ( ) [ ]，
// 连续 _ 折叠，首尾 _ . 空白去掉，扩展名仅保留字母数字（1~10 位），总长 ≤200 字节，空名回退 file。
func SanitizeFileName(name string) string {
	base := strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	base = strings.TrimSpace(base)

	var ext string
	if i := strings.LastIndex(base, "."); i > 0 {
		if candidate := base[i:]; validFileNameExt(candidate) {
			ext = candidate
			base = base[:i]
		}
	}

	var b strings.Builder
	lastUnderscore := false
	for _, r := range base {
		if isFileNameRune(r) {
			b.WriteRune(r)
			lastUnderscore = r == '_'
			continue
		}
		if lastUnderscore {
			continue
		}
		b.WriteByte('_')
		lastUnderscore = true
	}
	base = strings.Trim(b.String(), "_.")
	if base == "" {
		base = "file"
	}
	if limit := maxSanitizedFileNameBytes - len(ext); len(base) > limit {
		base = truncateFileNameBase(base, limit)
		if base == "" {
			base = "file"
		}
	}
	return base + ext
}

// 允许出现在清洗后文件名中的字符：中英文、数字与文件名常用安全符号。
func isFileNameRune(r rune) bool {
	if unicode.IsLetter(r) || unicode.IsDigit(r) {
		return true
	}
	switch r {
	case '-', '_', '.', '(', ')', '[', ']':
		return true
	default:
		return false
	}
}

// 扩展名仅接受 .字母数字（1~10 位）。
func validFileNameExt(ext string) bool {
	if len(ext) < 2 || len(ext) > 11 || ext[0] != '.' {
		return false
	}
	for _, r := range ext[1:] {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

// 按字节上限截断基名（不切坏 UTF-8），并去掉截断后残留的首尾 _ .。
func truncateFileNameBase(base string, limit int) string {
	if limit <= 0 {
		return ""
	}
	for len(base) > limit {
		_, size := utf8.DecodeLastRuneInString(base)
		base = base[:len(base)-size]
	}
	return strings.Trim(base, "_.")
}

var (
	// 定义正则表达式来匹配文件名
	// 匹配 filename="..." 格式
	reQuoted = regexp.MustCompile(`filename="([^"]+)"`)
	// 匹配 filename*=UTF-8''... 格式
	reEncoded = regexp.MustCompile(`filename\*\s*=\s*UTF-8''([^;]+)`)
	// 匹配没有引号的filename=格式
	reUnquoted = regexp.MustCompile(`filename=([^;]+)`)
)

// ParseDisposition 从Content-Disposition头中解析出原始文件名
// 兼容处理各种格式，包括inline和其他类型的disposition
func ParseDisposition(disposition string) string {
	if disposition == "" {
		return ""
	}
	var filename string

	// 优先级1: 使用RFC5987编码的文件名（filename*=UTF-8''）
	if matches := reEncoded.FindStringSubmatch(disposition); len(matches) > 1 {
		encodedName := matches[1]
		// URL解码
		if decodedName, err := url.QueryUnescape(encodedName); err == nil {
			filename = decodedName
		} else {
			filename = encodedName
		}
		return filename
	}

	// 优先级2: 使用引号包围的文件名
	if matches := reQuoted.FindStringSubmatch(disposition); len(matches) > 1 {
		quotedName := matches[1]
		// 如果文件名是URL编码的，尝试解码
		if decodedName, err := url.QueryUnescape(quotedName); err == nil {
			filename = decodedName
		} else {
			filename = quotedName
		}
		return filename
	}

	// 优先级3: 使用没有引号的文件名
	if matches := reUnquoted.FindStringSubmatch(disposition); len(matches) > 1 {
		unquotedName := strings.TrimSpace(matches[1])
		// 如果文件名是URL编码的，尝试解码
		if decodedName, err := url.QueryUnescape(unquotedName); err == nil {
			filename = decodedName
		} else {
			filename = unquotedName
		}
		return filename
	}

	return ""

}
