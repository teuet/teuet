package plugin

import (
	"io"
	"os"
	"os/exec"

	"golang.org/x/sys/windows"
)

// commandStdio owns the duplicated inheritable child handles and the pipe
// ends used by the parent. Only the three stdio handles are inherited.
type commandStdio struct {
	child  []windows.Handle
	parent []*os.File
	copies []func() error
	pipes  []*os.File
	input  *os.File
}

func (s *commandStdio) prepare(cmd *exec.Cmd) ([3]windows.Handle, error) {
	var handles [3]windows.Handle
	for i, stream := range []any{cmd.Stdin, cmd.Stdout, cmd.Stderr} {
		file, err := s.file(stream, i == 0)
		if err != nil {
			return handles, err
		}
		current := windows.CurrentProcess()
		if err := windows.DuplicateHandle(current, windows.Handle(file.Fd()), current, &handles[i], 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
			return handles, err
		}
		s.child = append(s.child, handles[i])
	}
	return handles, nil
}

func (s *commandStdio) file(stream any, input bool) (*os.File, error) {
	if file, ok := stream.(*os.File); ok {
		return file, nil
	}
	if stream == nil {
		file, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
		if err == nil {
			s.parent = append(s.parent, file)
		}
		return file, err
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	if input {
		s.parent = append(s.parent, reader)
		s.pipes = append(s.pipes, writer)
		s.input = writer
		s.copies = append(s.copies, func() error {
			defer writer.Close()
			_, _ = io.Copy(writer, stream.(io.Reader))
			return nil // a child may exit without consuming all its input
		})
		return reader, nil
	}
	s.parent = append(s.parent, writer)
	s.pipes = append(s.pipes, reader)
	s.copies = append(s.copies, func() error {
		defer reader.Close()
		_, err := io.Copy(stream.(io.Writer), reader)
		return err
	})
	return writer, nil
}

func (s *commandStdio) closeChild() {
	for _, h := range s.child {
		_ = windows.CloseHandle(h)
	}
}

func (s *commandStdio) closeAfterStart() {
	for _, file := range s.parent {
		_ = file.Close()
	}
}
