package workbench

import (
	"github.com/Lee-xeo/Claude-Cage/internal/storagepath"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
)

func (s *Server) validateStoragePlacement(directory string) error {
	target, err := storagepath.Physical(directory)
	if err != nil {
		return err
	}
	projects, err := s.projectPaths()
	if err != nil {
		return err
	}
	for _, project := range projects {
		physical, err := storagepath.Physical(project)
		if err != nil {
			return err
		}
		if storagepath.Overlap(physical, target) {
			return usererror.Russian("Каталог хранилища среды пересекается с общим проектом. Выберите отдельную папку вне проекта.")
		}
	}
	return nil
}
