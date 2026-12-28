import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Field, FieldDescription, FieldLabel } from "@/components/ui/field";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import type { SkillSpace } from "@/lib/skillhub-api";

export function SkillReviewDepartments({ space, selected, onChange, disabled }: {
  space?: SkillSpace; selected: string[]; onChange(ids: string[]): void; disabled?: boolean;
}) {
  if (space?.spaceType !== "company") return null;
  const departments = space.reviewDepartments ?? [];
  return <Field>
    <FieldLabel htmlFor="skill-review-departments">审核部门（至少两个）</FieldLabel>
    <Popover><PopoverTrigger asChild><Button id="skill-review-departments" type="button" variant="outline" disabled={disabled} className="justify-start">{selected.length ? `已选择 ${selected.length} 个部门` : "选择审核部门"}</Button></PopoverTrigger>
      <PopoverContent className="max-h-80 w-96 max-w-[90vw] overflow-auto" align="start">
        {departments.length === 0 ? <p className="text-sm text-muted-foreground">暂无配置有效审核人员的部门，请联系管理员。</p> : departments.map(department => <label key={department.spaceId} className="flex items-start gap-2 py-2 text-sm">
          <Checkbox checked={selected.includes(department.spaceId)} onCheckedChange={checked => onChange(checked ? [...selected, department.spaceId] : selected.filter(id => id !== department.spaceId))} />
          <span>{department.name}<span className="block text-xs text-muted-foreground">审核人：{department.approvers.map(person => person.name || person.userId).join("、")}{department.hrbp ? `；HRBP：${department.hrbp.name || department.hrbp.userId}` : ""}</span></span>
        </label>)}
      </PopoverContent>
    </Popover>
    {departments.filter(department => selected.includes(department.spaceId)).map(department => <p key={department.spaceId} className="text-sm">{department.name}：{department.approvers.map(person => person.name || person.userId).join("、")}{department.hrbp ? `；HRBP：${department.hrbp.name || department.hrbp.userId}` : ""}</p>)}
    <FieldDescription>自动关联部门审核人及已配置的 HRBP，合并去重后须全员通过。</FieldDescription>
  </Field>;
}
