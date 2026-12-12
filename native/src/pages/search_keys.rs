//! A lazy index for substring searches in an already loaded track list.
//! Keep strings together in source order. Sorting only permutes indices.

#[derive(Default)]
pub(super) struct SearchKeys {
    text: String,
    offsets: Vec<usize>,
}

impl SearchKeys {
    pub fn is_empty(&self) -> bool {
        self.offsets.is_empty()
    }

    pub fn build<T>(&mut self, rows: &[T], append: fn(&T, &mut String)) {
        self.text.clear();
        self.offsets.clear();
        self.offsets.reserve(rows.len() + 1);
        self.offsets.push(0);
        for row in rows {
            let start = self.text.len();
            append(row, &mut self.text);
            let key = &mut self.text[start..];
            if key.is_ascii() {
                key.make_ascii_lowercase();
            } else {
                // Case mapping can change the byte length and depends on
                // surrounding letters (e.g. final sigma) within this row.
                let lower = key.to_lowercase();
                self.text.truncate(start);
                self.text.push_str(&lower);
            }
            self.offsets.push(self.text.len());
        }
    }
}

impl std::ops::Index<usize> for SearchKeys {
    type Output = str;

    fn index(&self, i: usize) -> &str {
        &self.text[self.offsets[i]..self.offsets[i + 1]]
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn case_mapping_is_local_to_each_row_even_when_byte_lengths_change() {
        let mut keys = SearchKeys::default();
        let rows = ["ΟΣ", "ΣΟΣ", "İ", "I", "Édition", "", "a\0b"];
        keys.build(&rows, |s, text| text.push_str(s));
        for (i, row) in rows.iter().enumerate() {
            assert_eq!(keys[i], row.to_lowercase());
        }
        keys.build(&["Revised"], |s, text| text.push_str(s));
        assert_eq!(&keys[0], "revised");
    }
}
