import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Plus } from "lucide-react";
import { useState } from "react";

import { DataTableShell, ErrorAlert, FilterSelect, LoadingState, ModalShell, TableStateRow } from "@/components/governance-ui";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Field, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { listSkillTags, saveSkillTag, type SkillTag } from "@/lib/skillhub-api";

export function SkillTagPicker({ tags, selected, onChange, disabled, label = "技能标签（可选）" }: {
  tags: SkillTag[]; selected: string[]; onChange(ids: string[]): void; disabled?: boolean; label?: string;
}) {
  if (!tags.length) return null;
  return <fieldset disabled={disabled} className="min-w-0">
    <legend className="mb-2 text-sm font-medium">{label}</legend>
    <div className="flex max-h-36 flex-wrap gap-x-4 gap-y-2 overflow-y-auto">
      {tags.map(tag => <label className="flex min-w-0 items-start gap-2 text-sm" key={tag.tagId}>
        <Checkbox disabled={disabled} checked={selected.includes(tag.tagId)} onCheckedChange={checked => onChange(checked ? [...selected, tag.tagId] : selected.filter(id => id !== tag.tagId))} />
        <span className="break-all">{tag.name}</span>
      </label>)}
    </div>
  </fieldset>;
}

export function SkillTagBadges({ tags }: { tags?: SkillTag[] }) {
  return tags?.length ? <span className="flex flex-wrap gap-1">{tags.map(tag => <Badge className="max-w-full whitespace-normal break-all" key={tag.tagId} variant="outline">{tag.name}</Badge>)}</span> : null;
}

export function skillTagOptions(items: Array<{ tags?: SkillTag[] }>) {
  return [...new Map(items.flatMap(item => item.tags ?? []).map(tag => [tag.tagId, tag])).values()]
    .sort((left, right) => left.name.localeCompare(right.name, "zh-CN"));
}

export function SkillTagFilter({ tags, value, onChange }: { tags: SkillTag[]; value?: SkillTag; onChange(value?: SkillTag): void }) {
  const options = value && !tags.some(tag => tag.tagId === value.tagId) ? [...tags, value] : tags;
  return options.length > 0 ? <FilterSelect ariaLabel="筛选技能标签" value={value?.tagId ?? "all"} onChange={id => onChange(options.find(tag => tag.tagId === id))}>
    <option value="all">全部标签</option>
    {options.map(tag => <option key={tag.tagId} value={tag.tagId}>{tag.name}</option>)}
  </FilterSelect> : null;
}

export function SkillTagManager() {
  const queryClient = useQueryClient();
  const query = useQuery({ queryKey: ["skill-tags"], queryFn: listSkillTags });
  const [editor, setEditor] = useState<{ tag?: SkillTag } | null>(null);
  const [name, setName] = useState("");
  const mutation = useMutation({
    mutationFn: () => saveSkillTag({ tagId: editor?.tag?.tagId, name: name.trim() }),
    onSuccess: () => {
      setEditor(null);
      for (const key of ["skill-tags", "app-skill-tags", "skills", "skill", "app-skills", "app-skill"]) {
        void queryClient.invalidateQueries({ queryKey: [key] });
      }
    }
  });

  function openEditor(tag?: SkillTag) {
    mutation.reset();
    setName(tag?.name ?? "");
    setEditor({ tag });
  }

  function closeEditor() {
    if (!mutation.isPending) setEditor(null);
  }

  return <div className="grid gap-4">
    <div className="flex flex-wrap items-center justify-between gap-3">
      <h2 className="text-lg font-semibold">技能标签</h2>
      <Button variant="primary" onClick={() => openEditor()}><Plus data-icon="inline-start" aria-hidden="true" />新增标签</Button>
    </div>
    <DataTableShell dense minWidth={0}>
      <TableHeader><TableRow>
        <TableHead>标签名称</TableHead>
        <TableHead className="w-24 text-right">操作</TableHead>
      </TableRow></TableHeader>
      <TableBody>
        {query.isPending ? <TableStateRow colSpan={2}><LoadingState label="正在加载标签" /></TableStateRow> : null}
        {query.isError ? <TableStateRow colSpan={2} tone="danger"><ErrorAlert error={query.error}>标签加载失败</ErrorAlert></TableStateRow> : null}
        {query.data?.length === 0 ? <TableStateRow colSpan={2}>暂无标签</TableStateRow> : null}
        {query.data?.map(tag => <TableRow key={tag.tagId}>
          <TableCell className="break-all font-medium">{tag.name}</TableCell>
          <TableCell className="text-right"><Button size="sm" variant="secondary" aria-label={`改名：${tag.name}`} onClick={() => openEditor(tag)}>改名</Button></TableCell>
        </TableRow>)}
      </TableBody>
    </DataTableShell>
    <ModalShell open={editor !== null} title={editor?.tag ? "标签改名" : "新增标签"} onClose={closeEditor}>
      <form className="grid gap-3" onSubmit={event => { event.preventDefault(); if (editor && !mutation.isPending && name.trim()) mutation.mutate(); }}>
        <Field>
          <FieldLabel htmlFor="skill-tag-name">{editor?.tag ? "新名称" : "标签名称"}</FieldLabel>
          <Input id="skill-tag-name" disabled={mutation.isPending} value={name} maxLength={50} onChange={event => setName(event.target.value)} />
        </Field>
        {mutation.isError ? <ErrorAlert error={mutation.error}>{mutation.error.message}</ErrorAlert> : null}
        <div className="flex justify-end gap-2">
          <Button disabled={mutation.isPending} variant="outline" onClick={closeEditor}>取消</Button>
          <Button disabled={mutation.isPending || !name.trim()} type="submit" variant="primary">{editor?.tag ? "保存名称" : "新增标签"}</Button>
        </div>
      </form>
    </ModalShell>
  </div>;
}
