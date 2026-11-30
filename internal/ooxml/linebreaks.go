package ooxml

import (
	"bytes"
	"encoding/xml"
	"io"
	"strings"
)

// paragraphChild 记录段落某个直接子元素的原始区间，以及该元素内部（仅限 run）
// 可直接用于切分段落的换行位置。
type paragraphChild struct {
	span   xmlSpan
	isRun  bool
	isPPr  bool
	breaks []xmlSpan
}

type xmlSpan struct {
	start int
	end   int
}

// splitParagraphAtLineBreaks 把一个含文本换行（w:br 的 textWrapping 类型或缺省类型、
// w:cr）的段落拆成多个段落，返回每个段落的原始 XML。
//
// 只处理“换行元素直接位于段落一级 run 内”这一最常见形态；换行位于超链接、修订
// 等嵌套结构内时返回 false，保持原段落不动，避免破坏容器结构。含自动编号、
// 分节符或段前分页的段落也保持整块，避免编号/分页语义被复制。
func splitParagraphAtLineBreaks(blockXML string) ([]string, bool) {
	if !strings.HasPrefix(blockXML, "<w:p") || !strings.HasSuffix(blockXML, "</w:p>") {
		return nil, false
	}

	data := []byte(blockXML)
	decoder := xml.NewDecoder(bytes.NewReader(data))

	var (
		pStartEnd       = -1
		depth           = 0
		stack           []xml.StartElement
		children        []paragraphChild
		currentIndex    = -1
		pendingBreak    = -1
		hasNumbering    = false
		unsupported     = false
		splitBreakCount = 0
	)

	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, false
		}

		switch t := token.(type) {
		case xml.StartElement:
			start := startTagOffset(data, int(decoder.InputOffset()))
			if depth == 0 {
				if t.Name.Local != "p" {
					return nil, false
				}
				pStartEnd = int(decoder.InputOffset())
				depth = 1
				stack = append(stack, t)
				continue
			}

			if depth == 1 {
				children = append(children, paragraphChild{span: xmlSpan{start: start}})
				currentIndex = len(children) - 1
				switch t.Name.Local {
				case "pPr":
					// 段落属性按 OOXML 约束只能出现在首位；非首位的一律按普通内容处理。
					if len(children) == 1 {
						children[currentIndex].isPPr = true
					}
				case "r":
					children[currentIndex].isRun = true
				}
			}
			if t.Name.Local == "numPr" {
				hasNumbering = true
			}
			if isTextLineBreakElement(t) {
				if depth != 2 || len(stack) < 2 || stack[len(stack)-1].Name.Local != "r" {
					unsupported = true
				} else {
					pendingBreak = start
				}
			}

			depth++
			stack = append(stack, t)

		case xml.EndElement:
			popped := stack[len(stack)-1]
			depth--
			stack = stack[:len(stack)-1]

			if pendingBreak >= 0 && (popped.Name.Local == "br" || popped.Name.Local == "cr") {
				if currentIndex >= 0 {
					children[currentIndex].breaks = append(children[currentIndex].breaks, xmlSpan{
						start: pendingBreak,
						end:   int(decoder.InputOffset()),
					})
					splitBreakCount++
				}
				pendingBreak = -1
			}
			if depth == 1 && currentIndex >= 0 {
				children[currentIndex].span.end = int(decoder.InputOffset())
				currentIndex = -1
			}
		}
	}

	if pStartEnd < 0 || unsupported || hasNumbering || splitBreakCount == 0 {
		return nil, false
	}

	pPr := ""
	if len(children) > 0 && children[0].isPPr && children[0].span.start >= pStartEnd {
		pPr = blockXML[children[0].span.start:children[0].span.end]
		if pPrCarriesUnsafeSplitProperties(pPr) {
			return nil, false
		}
	}

	segments := make([]strings.Builder, 1)
	for _, child := range children {
		if child.isPPr {
			continue
		}
		if child.isRun && len(child.breaks) > 0 {
			fragments := splitRunAtLineBreaks(blockXML, child)
			for index, fragment := range fragments {
				if index > 0 {
					segments = append(segments, strings.Builder{})
				}
				if fragment != "" {
					segments[len(segments)-1].WriteString(fragment)
				}
			}
			continue
		}
		segments[len(segments)-1].WriteString(blockXML[child.span.start:child.span.end])
	}

	// 段落末尾的换行并不产生可见空行，去掉尾部空段以免凭空多出一个空段落。
	for len(segments) > 1 && segments[len(segments)-1].Len() == 0 {
		segments = segments[:len(segments)-1]
	}
	if len(segments) <= 1 {
		return nil, false
	}

	pStartTag := blockXML[:pStartEnd]
	result := make([]string, 0, len(segments))
	for index := range segments {
		openTag := pStartTag
		if index > 0 {
			openTag = stripParagraphIdentityAttributes(openTag)
		}
		var builder strings.Builder
		builder.WriteString(openTag)
		builder.WriteString(pPr)
		builder.WriteString(segments[index].String())
		builder.WriteString("</w:p>")
		result = append(result, builder.String())
	}
	return result, true
}

// splitRunAtLineBreaks 把一个直接位于段落下的 run 按换行位置切成多个 run，
// 每个片段复制原 run 的起始标签与 rPr。
func splitRunAtLineBreaks(blockXML string, child paragraphChild) []string {
	runXML := blockXML[child.span.start:child.span.end]
	tagEnd := strings.Index(runXML, ">")
	if tagEnd < 0 {
		return []string{runXML}
	}
	tagEnd++
	if !strings.HasSuffix(runXML, "</w:r>") {
		return []string{runXML}
	}

	startTag := runXML[:tagEnd]
	inner := runXML[tagEnd : len(runXML)-len("</w:r>")]
	rPr := ""
	rest := inner
	if rPrStart := strings.Index(inner, "<w:rPr"); rPrStart >= 0 && strings.TrimSpace(inner[:rPrStart]) == "" {
		if rPrEnd := strings.Index(inner[rPrStart:], "</w:rPr>"); rPrEnd >= 0 {
			rPrEnd += rPrStart + len("</w:rPr>")
			rPr = inner[:rPrEnd]
			rest = inner[rPrEnd:]
		}
	}

	restStart := child.span.start + tagEnd + len(rPr)
	fragments := make([]string, 0, len(child.breaks)+1)
	cursor := 0
	for _, lineBreak := range child.breaks {
		start := lineBreak.start - restStart
		end := lineBreak.end - restStart
		if start < cursor || end < start || end > len(rest) {
			return []string{runXML}
		}
		fragments = append(fragments, rest[cursor:start])
		cursor = end
	}
	fragments = append(fragments, rest[cursor:])

	result := make([]string, 0, len(fragments))
	for _, fragment := range fragments {
		if fragment == "" {
			result = append(result, "")
			continue
		}
		result = append(result, startTag+rPr+fragment+"</w:r>")
	}
	return result
}

// hasExplicitBreakElement 判断段落是否包含任何显式换行/分页/分栏元素。
// 重建整段的手动编号会丢弃这些元素，因此必须先拒绝。
func hasExplicitBreakElement(blockXML string) bool {
	decoder := xml.NewDecoder(strings.NewReader(blockXML))
	for {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		if element, ok := token.(xml.StartElement); ok {
			if element.Name.Local == "br" || element.Name.Local == "cr" {
				return true
			}
		}
	}
}

func isTextLineBreakElement(element xml.StartElement) bool {
	switch element.Name.Local {
	case "cr":
		return true
	case "br":
		kind := attrValue(element, "type")
		return kind == "" || kind == "textWrapping"
	default:
		return false
	}
}

func pPrCarriesUnsafeSplitProperties(pPr string) bool {
	return strings.Contains(pPr, "<w:sectPr") ||
		strings.Contains(pPr, "<w:pageBreakBefore") ||
		strings.Contains(pPr, "<w:framePr")
}

// stripParagraphIdentityAttributes 去掉后续段落的 w14:paraId / w14:textId，
// 避免拆分后多个段落共用同一个段落 ID。
func stripParagraphIdentityAttributes(startTag string) string {
	for _, attribute := range []string{"w14:paraId", "w14:textId"} {
		for {
			index := strings.Index(startTag, attribute)
			if index < 0 {
				break
			}
			if index > 0 && !isXMLSpace(startTag[index-1]) {
				break
			}
			equal := index + len(attribute)
			for equal < len(startTag) && isXMLSpace(startTag[equal]) {
				equal++
			}
			if equal >= len(startTag) || startTag[equal] != '=' {
				break
			}
			valueStart := equal + 1
			for valueStart < len(startTag) && isXMLSpace(startTag[valueStart]) {
				valueStart++
			}
			if valueStart >= len(startTag) {
				break
			}
			quote := startTag[valueStart]
			if quote != '"' && quote != '\'' {
				break
			}
			valueEndOffset := strings.IndexByte(startTag[valueStart+1:], quote)
			if valueEndOffset < 0 {
				break
			}
			valueEnd := valueStart + 1 + valueEndOffset + 1
			removeStart := index
			for removeStart > 0 && isXMLSpace(startTag[removeStart-1]) {
				removeStart--
			}
			startTag = startTag[:removeStart] + startTag[valueEnd:]
		}
	}
	return startTag
}

func isXMLSpace(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r'
}
